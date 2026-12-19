// Package store is the fleet web app's read model: the central bucket's reports, usage files and
// groups, in PostgreSQL (several replicas) or SQLite (one node, development). Writes are
// idempotent upserts keyed by the object's key, guarded by its ETag, version ID and modification
// time, so replays, duplicate events and concurrent replicas are harmless.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite" // registers the sqlite driver
)

// Kinds of object.
const (
	KindReport = "report"
	KindUsage  = "usage"
	KindGroup  = "group"
	// KindAccount is an account's admins, _accounts/<account>.json.
	KindAccount = "account"
	// KindAccountDefaults is the default account-admin role patterns, _accounts/_default.json.
	KindAccountDefaults = "account_defaults"
	// KindInvalid is an object at a report, usage, group or account key that isn't valid; its body is why.
	KindInvalid = "invalid"
)

// Object is one object of the bucket as stored.
type Object struct {
	Key          string
	Kind         string
	Month        string // usage files only
	ETag         string
	VersionID    string
	LastModified time.Time
	Body         []byte
}

// AuditEvent is one sign-in, sign-out or denied sign-in.
type AuditEvent struct {
	At      time.Time
	Event   string
	Subject string
	Email   string
	Roles   string
	// IP is the client's address; Remote is the raw peer address and X-Forwarded-For.
	IP     string
	Remote string
	Detail string
}

type dialect int

const (
	postgres dialect = iota
	sqlite
)

// Store is the read model.
type Store struct {
	db      *sql.DB
	dialect dialect
}

// Open connects to url: postgres://... (or postgresql://), or sqlite:<path> (sqlite::memory: for
// tests). It doesn't create the tables: call Migrate.
func Open(rawURL string) (*Store, error) {
	switch {
	case strings.HasPrefix(rawURL, "postgres://"), strings.HasPrefix(rawURL, "postgresql://"):
		return OpenPostgres(rawURL, nil)
	case strings.HasPrefix(rawURL, "sqlite:"):
		path := strings.TrimPrefix(strings.TrimPrefix(rawURL, "sqlite:"), "//")
		if path == "" {
			return nil, errors.New("database URL sqlite:<path>: no path")
		}
		dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
		if path == ":memory:" {
			dsn = "file::memory:"
		}
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			return nil, err
		}
		// One writer at a time, and one in-memory database.
		db.SetMaxOpenConns(1)
		return &Store{db: db, dialect: sqlite}, nil
	}
	return nil, errors.New("database URL: use postgres://user@host/db or sqlite:<path>")
}

// PasswordFunc returns the password of a new connection: for RDS IAM authentication, a token that
// is valid for 15 minutes. It is asked only when a connection opens.
type PasswordFunc func(ctx context.Context, host string, port uint16, user string) (string, error)

// OpenPostgres connects to a postgres:// URL; password, if not nil, gives each new connection's
// password.
func OpenPostgres(rawURL string, password PasswordFunc) (*Store, error) {
	cc, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return nil, fmt.Errorf("database URL: %w", err)
	}
	var opts []stdlib.OptionOpenDB
	if password != nil {
		opts = append(opts, stdlib.OptionBeforeConnect(func(ctx context.Context, c *pgx.ConnConfig) error {
			pw, err := password(ctx, c.Host, c.Port, c.User)
			if err != nil {
				return fmt.Errorf("database password: %w", err)
			}
			c.Password = pw
			return nil
		}))
	}
	db := stdlib.OpenDB(*cc, opts...)
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	return &Store{db: db, dialect: postgres}, nil
}

// WithPassword sets the password of a postgres:// URL, for a password kept apart (an RDS-managed
// secret). Other URLs are returned as they are.
func WithPassword(rawURL, password string) (string, error) {
	if password == "" || (!strings.HasPrefix(rawURL, "postgres://") && !strings.HasPrefix(rawURL, "postgresql://")) {
		return rawURL, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", errors.New("database URL: can't parse it")
	}
	if u.User == nil || u.User.Username() == "" {
		return "", errors.New("database URL: a separate password needs a user name in the URL")
	}
	u.User = url.UserPassword(u.User.Username(), password)
	return u.String(), nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Ping checks the database.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// q rewrites ? placeholders for the dialect.
func (s *Store) q(query string) string {
	if s.dialect != postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// migrationLock is the advisory lock key replicas take while creating the tables.
const migrationLock = 0x62656472 // "bedr"

// Migrate creates the tables. Replicas may run it at once.
func (s *Store) Migrate(ctx context.Context) error {
	auditID := "id BIGSERIAL PRIMARY KEY"
	if s.dialect == sqlite {
		auditID = "id INTEGER PRIMARY KEY AUTOINCREMENT"
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS fleet_objects (
			key TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			month TEXT NOT NULL DEFAULT '',
			etag TEXT NOT NULL,
			version_id TEXT NOT NULL DEFAULT '',
			last_modified BIGINT NOT NULL,
			body TEXT NOT NULL,
			ingested_at BIGINT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS fleet_objects_kind_month ON fleet_objects (kind, month)`,
		`CREATE TABLE IF NOT EXISTS fleet_meta (name TEXT PRIMARY KEY, value BIGINT NOT NULL)`,
		`INSERT INTO fleet_meta (name, value) VALUES ('generation', 0) ON CONFLICT (name) DO NOTHING`,
		`CREATE TABLE IF NOT EXISTS fleet_audit (` + auditID + `,
			at BIGINT NOT NULL,
			event TEXT NOT NULL,
			subject TEXT NOT NULL,
			email TEXT NOT NULL,
			roles TEXT NOT NULL,
			remote TEXT NOT NULL,
			detail TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS fleet_audit_at ON fleet_audit (at)`,
		// The Sign-ins page filters by person, event and role, newest first.
		`CREATE INDEX IF NOT EXISTS fleet_audit_email_at ON fleet_audit (email, at)`,
		`CREATE INDEX IF NOT EXISTS fleet_audit_event_at ON fleet_audit (event, at)`,
		`CREATE INDEX IF NOT EXISTS fleet_audit_roles_at ON fleet_audit (roles, at)`,
		// Older versions kept OpenID Connect ID tokens here.
		`DROP TABLE IF EXISTS fleet_logout_hints`,
		`CREATE TABLE IF NOT EXISTS fleet_login_nonces (nonce TEXT PRIMARY KEY, expires BIGINT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS fleet_login_nonces_expires ON fleet_login_nonces (expires)`,
		`CREATE TABLE IF NOT EXISTS fleet_login_codes (id TEXT PRIMARY KEY, principal TEXT NOT NULL, expires BIGINT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS fleet_login_codes_expires ON fleet_login_codes (expires)`,
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if s.dialect == postgres {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLock); err != nil {
			return err
		}
	}
	for _, st := range stmts {
		if _, err := tx.ExecContext(ctx, st); err != nil {
			return fmt.Errorf("creating the tables: %w", err)
		}
	}
	if err := s.addColumn(ctx, tx, "fleet_audit", "ip", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("creating the tables: %w", err)
	}
	return tx.Commit()
}

// addColumn adds a column to a table made by an older version.
func (s *Store) addColumn(ctx context.Context, tx *sql.Tx, table, column, def string) error {
	if s.dialect == postgres {
		_, err := tx.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN IF NOT EXISTS `+column+` `+def)
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := tx.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+column+` `+def)
	return err
}

// Upsert stores o unless the stored object is newer or the same (ETag and version ID); changed
// says whether it was written.
func (s *Store) Upsert(ctx context.Context, o Object) (changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := tx.ExecContext(ctx, s.q(`INSERT INTO fleet_objects (key, kind, month, etag, version_id, last_modified, body, ingested_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET kind = excluded.kind, month = excluded.month, etag = excluded.etag,
			version_id = excluded.version_id, last_modified = excluded.last_modified, body = excluded.body,
			ingested_at = excluded.ingested_at
		WHERE excluded.last_modified >= fleet_objects.last_modified
			AND (fleet_objects.etag <> excluded.etag OR fleet_objects.version_id <> excluded.version_id)`),
		o.Key, o.Kind, o.Month, o.ETag, o.VersionID, o.LastModified.UnixMilli(), string(o.Body), time.Now().UnixMilli())
	if err != nil {
		return false, fmt.Errorf("storing %s: %w", o.Key, err)
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return false, nil
	}
	if err := bump(ctx, tx); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// Delete removes the object at key if it was last modified no later than seenGone, when its absence
// was observed, so a delete never removes an object written after it.
func (s *Store) Delete(ctx context.Context, key string, seenGone time.Time) (changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := tx.ExecContext(ctx, s.q(`DELETE FROM fleet_objects WHERE key = ? AND last_modified <= ?`), key, seenGone.UnixMilli())
	if err != nil {
		return false, fmt.Errorf("deleting %s: %w", key, err)
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return false, nil
	}
	if err := bump(ctx, tx); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func bump(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE fleet_meta SET value = value + 1 WHERE name = 'generation'`)
	return err
}

// Generation changes whenever an object is written or deleted.
func (s *Store) Generation(ctx context.Context) (int64, error) {
	var g int64
	err := s.db.QueryRowContext(ctx, `SELECT value FROM fleet_meta WHERE name = 'generation'`).Scan(&g)
	return g, err
}

// Stored is what the store has of an object, to tell whether the bucket's copy changed.
type Stored struct {
	ETag         string
	LastModified time.Time
}

// Index lists every stored object's ETag and modification time by key.
func (s *Store) Index(ctx context.Context) (map[string]Stored, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, etag, last_modified FROM fleet_objects`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]Stored{}
	for rows.Next() {
		var k, e string
		var lm int64
		if err := rows.Scan(&k, &e, &lm); err != nil {
			return nil, err
		}
		out[k] = Stored{ETag: e, LastModified: time.UnixMilli(lm).UTC()}
	}
	return out, rows.Err()
}

// Load reads the reports, the groups and the usage files of fromMonth (YYYY-MM) on.
func (s *Store) Load(ctx context.Context, fromMonth string) ([]Object, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT key, kind, month, etag, version_id, last_modified, body FROM fleet_objects
		WHERE kind <> ? OR month >= ? ORDER BY key`), KindUsage, fromMonth)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Object
	for rows.Next() {
		var o Object
		var lm int64
		var body string
		if err := rows.Scan(&o.Key, &o.Kind, &o.Month, &o.ETag, &o.VersionID, &lm, &body); err != nil {
			return nil, err
		}
		o.LastModified, o.Body = time.UnixMilli(lm).UTC(), []byte(body)
		out = append(out, o)
	}
	return out, rows.Err()
}

// Audit records an event.
func (s *Store) Audit(ctx context.Context, e AuditEvent) error {
	_, err := s.db.ExecContext(ctx, s.q(`INSERT INTO fleet_audit (at, event, subject, email, roles, ip, remote, detail) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`),
		e.At.UnixMilli(), e.Event, e.Subject, e.Email, e.Roles, e.IP, e.Remote, e.Detail)
	return err
}

// AuditFilter picks audit events: each field set narrows them.
type AuditFilter struct {
	Event string
	// Role is global, group (any group admin), account (any account or setup admin), user (a
	// Bedrock user, on My usage) or none.
	Role  string
	Email string
	// From and To bound the time, To excluded.
	From, To      time.Time
	Offset, Limit int
}

const auditCols = `at, event, subject, email, roles, ip, remote, detail`

// AuditLog returns the events f picks, newest first.
func (s *Store) AuditLog(ctx context.Context, f AuditFilter) ([]AuditEvent, error) {
	var where []string
	var args []any
	add := func(cond string, a ...any) { where, args = append(where, cond), append(args, a...) }
	if f.Event != "" {
		add(`event = ?`, f.Event)
	}
	switch f.Role {
	case "":
	case "group":
		// A range rather than LIKE, so both databases use the index.
		add(`roles >= ? AND roles < ?`, "group:", "group;")
	case "user":
		add(`roles >= ? AND roles < ?`, "user:", "user;")
	case "account":
		// "account:..." alone, or after a group admin's groups.
		add(`((roles >= ? AND roles < ?) OR roles LIKE ?)`, "account:", "account;", "%;account:%")
	case "setup":
		// "setup:..." alone, or after a group/account admin's grants.
		add(`((roles >= ? AND roles < ?) OR roles LIKE ?)`, "setup:", "setup;", "%;setup:%")
	default:
		add(`roles = ?`, f.Role)
	}
	if f.Email != "" {
		add(`email = ?`, f.Email)
	}
	if !f.From.IsZero() {
		add(`at >= ?`, f.From.UnixMilli())
	}
	if !f.To.IsZero() {
		add(`at < ?`, f.To.UnixMilli())
	}
	q := `SELECT ` + auditCols + ` FROM fleet_audit`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	q += ` ORDER BY at DESC, id DESC LIMIT ? OFFSET ?`
	if f.Limit <= 0 {
		f.Limit = 100
	}
	return s.auditRows(ctx, q, append(args, f.Limit, max(f.Offset, 0))...)
}

func (s *Store) auditRows(ctx context.Context, q string, args ...any) ([]AuditEvent, error) {
	rows, err := s.db.QueryContext(ctx, s.q(q), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AuditEvent
	for rows.Next() {
		var e AuditEvent
		var at int64
		if err := rows.Scan(&at, &e.Event, &e.Subject, &e.Email, &e.Roles, &e.IP, &e.Remote, &e.Detail); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// AuditOptions are the events and people in the log, for the Sign-ins page's filters.
func (s *Store) AuditOptions(ctx context.Context) (events, people []string, err error) {
	col := func(q string) ([]string, error) {
		rows, err := s.db.QueryContext(ctx, q)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, rows.Err()
	}
	if events, err = col(`SELECT DISTINCT event FROM fleet_audit ORDER BY event`); err != nil {
		return nil, nil, err
	}
	people, err = col(`SELECT DISTINCT email FROM fleet_audit WHERE email <> '' ORDER BY email`)
	return events, people, err
}

// LastSignIns is each person's latest sign-in or denied sign-in, newest first.
func (s *Store) LastSignIns(ctx context.Context) ([]AuditEvent, error) {
	evs, err := s.auditRows(ctx, `SELECT a.at, a.event, a.subject, a.email, a.roles, a.ip, a.remote, a.detail FROM fleet_audit a
		JOIN (SELECT email, MAX(at) AS last FROM fleet_audit WHERE email <> '' AND event IN ('sign-in', 'denied') GROUP BY email) m
			ON a.email = m.email AND a.at = m.last
		WHERE a.event IN ('sign-in', 'denied') ORDER BY a.at DESC, a.id DESC`)
	if err != nil {
		return nil, err
	}
	// Two events in the same millisecond: keep the later one.
	seen := map[string]bool{}
	out := evs[:0]
	for _, e := range evs {
		if !seen[e.Email] {
			seen[e.Email] = true
			out = append(out, e)
		}
	}
	return out, nil
}

// PruneAudit deletes the events before cutoff, batch rows at a time so no statement holds the
// table for long, and says how many it deleted.
func (s *Store) PruneAudit(ctx context.Context, cutoff time.Time, batch int) (int64, error) {
	var total int64
	for {
		r, err := s.db.ExecContext(ctx, s.q(`DELETE FROM fleet_audit WHERE id IN (SELECT id FROM fleet_audit WHERE at < ? ORDER BY at LIMIT ?)`),
			cutoff.UnixMilli(), batch)
		if err != nil {
			return total, err
		}
		n, _ := r.RowsAffected()
		total += n
		if n < int64(batch) {
			return total, nil
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
	}
}

// UseNonce records a sign-in request's nonce until expires. It returns false if the nonce was
// recorded already: of replicas recording the same nonce at once, one gets true.
func (s *Store) UseNonce(ctx context.Context, nonce string, expires time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, s.q(`INSERT INTO fleet_login_nonces (nonce, expires) VALUES (?, ?) ON CONFLICT (nonce) DO NOTHING`),
		nonce, expires.Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// PutLoginCode stores a one-time sign-in code's sealed principal until expires.
func (s *Store) PutLoginCode(ctx context.Context, id, sealed string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, s.q(`INSERT INTO fleet_login_codes (id, principal, expires) VALUES (?, ?, ?)`), id, sealed, expires.Unix())
	return err
}

// TakeLoginCode deletes a code and returns its sealed principal ("" when there is none or it
// expired). Of replicas taking the same code at once, one gets it.
func (s *Store) TakeLoginCode(ctx context.Context, id string, now time.Time) (string, error) {
	var sealed string
	var expires int64
	err := s.db.QueryRowContext(ctx, s.q(`DELETE FROM fleet_login_codes WHERE id = ? RETURNING principal, expires`), id).Scan(&sealed, &expires)
	if errors.Is(err, sql.ErrNoRows) || err == nil && expires <= now.Unix() {
		return "", nil
	}
	return sealed, err
}

// DeleteExpiredLogins deletes expired nonces and codes. Replicas may run it at once.
func (s *Store) DeleteExpiredLogins(ctx context.Context, now time.Time) (int64, error) {
	var total int64
	for _, t := range []string{"fleet_login_nonces", "fleet_login_codes"} {
		res, err := s.db.ExecContext(ctx, s.q(`DELETE FROM `+t+` WHERE expires <= ?`), now.Unix())
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

// Lease is held leadership: one replica syncs the bucket.
type Lease interface {
	// Alive checks the lease is still held.
	Alive(ctx context.Context) bool
	Release()
}

// leaderLock is the advisory lock key of the syncing replica.
const leaderLock = 0x666c6565 // "flee"

// TryLead takes the leader lease if no other replica holds it. With SQLite (one node) it always
// succeeds. A PostgreSQL lease is a session advisory lock: it ends with its connection, so a
// replica that dies or loses the database gives it up.
func (s *Store) TryLead(ctx context.Context) (Lease, bool, error) {
	if s.dialect == sqlite {
		return nopLease{}, true, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	var ok bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, leaderLock).Scan(&ok); err != nil {
		_ = conn.Close()
		return nil, false, err
	}
	if !ok {
		_ = conn.Close()
		return nil, false, nil
	}
	return &pgLease{conn: conn}, true, nil
}

type nopLease struct{}

func (nopLease) Alive(context.Context) bool { return true }
func (nopLease) Release()                   {}

type pgLease struct{ conn *sql.Conn }

func (l *pgLease) Alive(ctx context.Context) bool { return l.conn.PingContext(ctx) == nil }

func (l *pgLease) Release() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = l.conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, leaderLock)
	_ = l.conn.Close()
}

// iamUserRE is a PostgreSQL role name that needs no quoting.
var iamUserRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// SetupIAMUser makes user a login role that signs in with RDS IAM authentication (rds_iam), and
// gives it the app's tables: CONNECT on the database, USAGE and CREATE on schema public, and the
// ownership of the public tables the current (master) user owns, so that the app can migrate them.
// The current user becomes a member of user (with SET), as handing tables over needs. It can
// run again. Only for PostgreSQL on RDS or Aurora.
func (s *Store) SetupIAMUser(ctx context.Context, user string) error {
	if s.dialect != postgres {
		return errors.New("IAM database authentication is only for PostgreSQL on RDS or Aurora")
	}
	if !iamUserRE.MatchString(user) {
		return fmt.Errorf("database user %q: use lower-case letters, digits and _", user)
	}
	stmts := []string{
		`DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'rds_iam') THEN
    RAISE EXCEPTION 'no rds_iam role: this is not PostgreSQL on RDS or Aurora';
  END IF;
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '` + user + `') THEN
    CREATE ROLE ` + user + ` LOGIN;
  END IF;
END $$`,
		`GRANT rds_iam TO ` + user,
		`DO $$ BEGIN
  -- PostgreSQL 16 lets the creator administer the role, but not SET ROLE to it, which ALTER
  -- TABLE ... OWNER needs.
  IF current_setting('server_version_num')::int >= 160000 THEN
    EXECUTE format('GRANT %I TO %I WITH SET TRUE', '` + user + `', current_user);
  ELSIF NOT pg_has_role(current_user, '` + user + `', 'MEMBER') THEN
    EXECUTE format('GRANT %I TO %I', '` + user + `', current_user);
  END IF;
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO %I', current_database(), '` + user + `');
END $$`,
		`GRANT USAGE, CREATE ON SCHEMA public TO ` + user,
		`DO $$ DECLARE t text; BEGIN
  FOR t IN SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tableowner = current_user LOOP
    EXECUTE format('ALTER TABLE public.%I OWNER TO %I', t, '` + user + `');
  END LOOP;
END $$`,
	}
	for _, q := range stmts {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("set up the IAM database user: %w", err)
		}
	}
	return nil
}
