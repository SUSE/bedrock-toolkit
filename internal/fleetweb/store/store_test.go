package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	url := "sqlite:" + filepath.Join(t.TempDir(), "fleet.db")
	if pg := os.Getenv("BEDROCK_FLEET_TEST_POSTGRES_URL"); pg != "" {
		url = pg
	}
	s, err := Open(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if s.dialect == postgres {
		for _, st := range []string{`DELETE FROM fleet_objects`, `DELETE FROM fleet_audit`, `UPDATE fleet_meta SET value = 0`} {
			if _, err := s.db.ExecContext(ctx, st); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s
}

func TestUpsertIsIdempotentAndIgnoresOlder(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	o := Object{Key: "111122223333/a.json", Kind: KindReport, ETag: `"e1"`, LastModified: t0, Body: []byte(`{"id":"a"}`)}

	if ch, err := s.Upsert(ctx, o); err != nil || !ch {
		t.Fatalf("first upsert: changed=%v err=%v", ch, err)
	}
	g1, _ := s.Generation(ctx)
	if ch, err := s.Upsert(ctx, o); err != nil || ch {
		t.Fatalf("replay: changed=%v err=%v", ch, err)
	}
	if g, _ := s.Generation(ctx); g != g1 {
		t.Fatalf("replay bumped the generation: %d -> %d", g1, g)
	}

	older := o
	older.ETag, older.LastModified, older.Body = `"e0"`, t0.Add(-time.Hour), []byte(`{"id":"old"}`)
	if ch, err := s.Upsert(ctx, older); err != nil || ch {
		t.Fatalf("older upsert: changed=%v err=%v", ch, err)
	}

	newer := o
	newer.ETag, newer.LastModified, newer.Body = `"e2"`, t0.Add(time.Minute), []byte(`{"id":"new"}`)
	if ch, err := s.Upsert(ctx, newer); err != nil || !ch {
		t.Fatalf("newer upsert: changed=%v err=%v", ch, err)
	}
	objs, err := s.Load(ctx, "2000-01")
	if err != nil || len(objs) != 1 || string(objs[0].Body) != `{"id":"new"}` || objs[0].ETag != `"e2"` {
		t.Fatalf("load = %+v, %v", objs, err)
	}
	if g, _ := s.Generation(ctx); g != g1+1 {
		t.Fatalf("generation = %d, want %d", g, g1+1)
	}
}

func TestDeleteKeepsNewerObject(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	o := Object{Key: "_groups/eng.json", Kind: KindGroup, ETag: `"e1"`, LastModified: t0, Body: []byte(`{}`)}
	if _, err := s.Upsert(ctx, o); err != nil {
		t.Fatal(err)
	}
	if ch, err := s.Delete(ctx, o.Key, t0.Add(-time.Second)); err != nil || ch {
		t.Fatalf("stale delete: changed=%v err=%v", ch, err)
	}

	// KindAccountDefaults round-trips through Upsert, Load and Delete cleanly.
	def := Object{Key: "_accounts/_default.json", Kind: KindAccountDefaults, ETag: `"d1"`, LastModified: t0, Body: []byte(`{"schema":1,"roles":["AWSReservedSSO_AWSAdministratorAccess_*"]}`)}
	if ch, err := s.Upsert(ctx, def); err != nil || !ch {
		t.Fatalf("upsert defaults: changed=%v err=%v", ch, err)
	}
	objs, err := s.Load(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range objs {
		if x.Key == def.Key && x.Kind == KindAccountDefaults && strings.Contains(string(x.Body), "AWSReservedSSO_AWSAdministratorAccess_*") {
			found = true
		}
	}
	if !found {
		t.Fatalf("defaults not loaded: %+v", objs)
	}
	if ch, err := s.Delete(ctx, def.Key, t0); err != nil || !ch {
		t.Fatalf("delete defaults: changed=%v err=%v", ch, err)
	}
	if ch, err := s.Delete(ctx, o.Key, t0.Add(time.Second)); err != nil || !ch {
		t.Fatalf("delete: changed=%v err=%v", ch, err)
	}
	if ch, err := s.Delete(ctx, o.Key, t0.Add(time.Second)); err != nil || ch {
		t.Fatalf("second delete: changed=%v err=%v", ch, err)
	}
	idx, err := s.Index(ctx)
	if err != nil || len(idx) != 0 {
		t.Fatalf("index = %v, %v", idx, err)
	}
}

func TestLoadSkipsOldUsage(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	t0 := time.Now().UTC()
	for _, o := range []Object{
		{Key: "111122223333/a.json", Kind: KindReport, ETag: "1", LastModified: t0, Body: []byte(`{}`)},
		{Key: "111122223333/a/usage/2024-01.json", Kind: KindUsage, Month: "2024-01", ETag: "2", LastModified: t0, Body: []byte(`{}`)},
		{Key: "111122223333/a/usage/2026-04.json", Kind: KindUsage, Month: "2026-04", ETag: "3", LastModified: t0, Body: []byte(`{}`)},
	} {
		if _, err := s.Upsert(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	objs, err := s.Load(ctx, "2025-01")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range objs {
		keys = append(keys, o.Key)
	}
	if len(keys) != 2 || keys[0] != "111122223333/a.json" || keys[1] != "111122223333/a/usage/2026-04.json" {
		t.Fatalf("keys = %v", keys)
	}
	idx, _ := s.Index(ctx)
	if len(idx) != 3 || idx["111122223333/a.json"].ETag != "1" {
		t.Fatalf("index = %v", idx)
	}
}

func TestAudit(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	events := []AuditEvent{
		{Event: "sign-in", Email: "achen@example.com", Roles: "global"},
		{Event: "denied", Email: "mallory@example.com", Roles: "none"},
		{Event: "sign-in", Email: "bsmith@example.com", Roles: "group:team-a,team-b"},
		{Event: "sign-out", Email: "achen@example.com", Roles: "global"},
		{Event: "sign-in", Email: "bsmith@example.com", Roles: "group:team-a"},
	}
	for i, e := range events {
		e.At, e.Subject, e.IP, e.Remote = t0.Add(time.Duration(i)*time.Hour), "s", "203.0.113.7", "10.0.0.2:5555 (forwarded for 203.0.113.7)"
		if err := s.Audit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	emails := func(f AuditFilter) []string {
		t.Helper()
		log, err := s.AuditLog(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range log {
			out = append(out, e.Event+" "+e.Email)
		}
		return out
	}
	for name, c := range map[string]struct {
		f    AuditFilter
		want []string
	}{
		"newest first": {AuditFilter{Limit: 2}, []string{"sign-in bsmith@example.com", "sign-out achen@example.com"}},
		"next page":    {AuditFilter{Limit: 2, Offset: 2}, []string{"sign-in bsmith@example.com", "denied mallory@example.com"}},
		"event":        {AuditFilter{Event: "denied"}, []string{"denied mallory@example.com"}},
		"group role":   {AuditFilter{Role: "group"}, []string{"sign-in bsmith@example.com", "sign-in bsmith@example.com"}},
		"global role":  {AuditFilter{Role: "global", Event: "sign-in"}, []string{"sign-in achen@example.com"}},
		"person":       {AuditFilter{Email: "achen@example.com"}, []string{"sign-out achen@example.com", "sign-in achen@example.com"}},
		"time range":   {AuditFilter{From: t0.Add(time.Hour), To: t0.Add(3 * time.Hour)}, []string{"sign-in bsmith@example.com", "denied mallory@example.com"}},
	} {
		if got := emails(c.f); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	log, _ := s.AuditLog(ctx, AuditFilter{Limit: 1})
	if log[0].IP != "203.0.113.7" || !strings.Contains(log[0].Remote, "forwarded for") {
		t.Errorf("addresses not kept: %+v", log[0])
	}
	evs, people, err := s.AuditOptions(ctx)
	if err != nil || !slices.Equal(evs, []string{"denied", "sign-in", "sign-out"}) || len(people) != 3 || people[0] != "achen@example.com" {
		t.Errorf("options = %v %v, %v", evs, people, err)
	}
	last, err := s.LastSignIns(ctx)
	if err != nil || len(last) != 3 || last[0].Email != "bsmith@example.com" || last[0].Roles != "group:team-a" ||
		last[1].Event != "denied" || last[2].Email != "achen@example.com" || last[2].Event != "sign-in" {
		t.Errorf("last sign-ins = %+v, %v", last, err)
	}
}

func TestAuditAccountRole(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	t0 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i, roles := range []string{"account:444455556666", "group:team-a;account:444455556666", "setup:444455556666/b1", "group:team-a;setup:111122223333/dev", "group:team-a", "global", "user:111122223333/dev"} {
		if err := s.Audit(ctx, AuditEvent{At: t0.Add(time.Duration(i) * time.Hour), Event: "sign-in", Email: roles + "@example.com", Roles: roles}); err != nil {
			t.Fatal(err)
		}
	}
	for role, want := range map[string][]string{
		"account": {"group:team-a;account:444455556666@example.com", "account:444455556666@example.com"},
		"setup":   {"group:team-a;setup:111122223333/dev@example.com", "setup:444455556666/b1@example.com"},
		"group":   {"group:team-a@example.com", "group:team-a;setup:111122223333/dev@example.com", "group:team-a;account:444455556666@example.com"},
		"user":    {"user:111122223333/dev@example.com"},
	} {
		log, err := s.AuditLog(ctx, AuditFilter{Role: role})
		var got []string
		for _, e := range log {
			got = append(got, e.Email)
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v (%v)", role, got, want, err)
		}
	}
}

func TestPruneAudit(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	t0 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := range 25 {
		if err := s.Audit(ctx, AuditEvent{At: t0.Add(time.Duration(i) * time.Hour), Event: "sign-in", Email: "a@example.com"}); err != nil {
			t.Fatal(err)
		}
	}
	// 23 are older than the cutoff: three batches of 10, the last one short.
	n, err := s.PruneAudit(ctx, t0.Add(23*time.Hour), 10)
	if err != nil || n != 23 {
		t.Fatalf("pruned %d, %v; want 23", n, err)
	}
	left, _ := s.AuditLog(ctx, AuditFilter{})
	if len(left) != 2 || left[1].At != t0.Add(23*time.Hour) {
		t.Errorf("left = %+v", left)
	}
	if n, err := s.PruneAudit(ctx, t0.Add(23*time.Hour), 10); err != nil || n != 0 {
		t.Errorf("second prune = %d, %v", n, err)
	}
}

func TestMigrateAddsTheIPColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := Open("sqlite:" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	// The table as the first version made it, with an event in it.
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE fleet_audit (id INTEGER PRIMARY KEY AUTOINCREMENT, at BIGINT NOT NULL,
		event TEXT NOT NULL, subject TEXT NOT NULL, email TEXT NOT NULL, roles TEXT NOT NULL, remote TEXT NOT NULL, detail TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO fleet_audit (at, event, subject, email, roles, remote, detail) VALUES (1, 'sign-in', 's', 'a@example.com', 'global', '127.0.0.1:1', '')`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	log, err := s.AuditLog(ctx, AuditFilter{})
	if err != nil || len(log) != 1 || log[0].IP != "" || log[0].Remote != "127.0.0.1:1" {
		t.Fatalf("old event = %+v, %v", log, err)
	}
}

func TestLoginTickets(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.UseNonce(ctx, "n1", now.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("first use = %v, %v", ok, err)
	}
	if ok, err := s.UseNonce(ctx, "n1", now.Add(time.Minute)); err != nil || ok {
		t.Fatalf("replayed nonce = %v, %v; want refused", ok, err)
	}
	must(s.PutLoginCode(ctx, "a", "sealed-a", now.Add(time.Minute)))
	must(s.PutLoginCode(ctx, "late", "y", now.Add(-time.Second)))
	if s.PutLoginCode(ctx, "a", "other", now.Add(time.Minute)) == nil {
		t.Fatal("a code was stored twice")
	}
	if h, err := s.TakeLoginCode(ctx, "a", now); err != nil || h != "sealed-a" {
		t.Fatalf("take a = %q, %v", h, err)
	}
	if h, err := s.TakeLoginCode(ctx, "a", now); err != nil || h != "" {
		t.Fatalf("second take a = %q, %v; want none", h, err)
	}
	if h, err := s.TakeLoginCode(ctx, "late", now); err != nil || h != "" {
		t.Fatalf("take expired = %q, %v; want none", h, err)
	}
	must(s.PutLoginCode(ctx, "gone", "x", now.Add(-time.Second)))
	if n, err := s.DeleteExpiredLogins(ctx, now.Add(2*time.Minute)); err != nil || n != 2 {
		t.Fatalf("delete expired = %d, %v; want 2 (n1, gone)", n, err)
	}
}

func TestTryLead(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	l, ok, err := s.TryLead(ctx)
	if err != nil || !ok || !l.Alive(ctx) {
		t.Fatalf("lead: ok=%v err=%v", ok, err)
	}
	if s.dialect == postgres {
		if _, ok, err := s.TryLead(ctx); err != nil || ok {
			t.Fatalf("second lead while held: ok=%v err=%v", ok, err)
		}
	}
	l.Release()
	l2, ok, err := s.TryLead(ctx)
	if err != nil || !ok {
		t.Fatalf("lead after release: ok=%v err=%v", ok, err)
	}
	l2.Release()
}

func TestOpenAndPassword(t *testing.T) {
	if _, err := Open("mysql://x"); err == nil {
		t.Fatal("mysql accepted")
	}
	if _, err := Open("sqlite:"); err == nil {
		t.Fatal("empty sqlite path accepted")
	}
	got, err := WithPassword("postgres://fleet@db.example.com:5432/fleet?sslmode=require", "p@ss/word")
	if err != nil || got != "postgres://fleet:p%40ss%2Fword@db.example.com:5432/fleet?sslmode=require" {
		t.Fatalf("WithPassword = %q, %v", got, err)
	}
	if _, err := WithPassword("postgres://db.example.com/fleet", "x"); err == nil {
		t.Fatal("password without user accepted")
	}
	if got, _ := WithPassword("sqlite:/tmp/x.db", "x"); got != "sqlite:/tmp/x.db" {
		t.Fatalf("sqlite changed: %q", got)
	}
}

func TestRebind(t *testing.T) {
	s := &Store{dialect: postgres}
	if got := s.q("a = ? AND b = ?"); got != "a = $1 AND b = $2" {
		t.Fatal(got)
	}
}

func TestSetupIAMUser(t *testing.T) {
	ctx := context.Background()
	lite, err := Open("sqlite::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lite.Close() }()
	if err := lite.SetupIAMUser(ctx, "fleet_app"); err == nil {
		t.Error("sqlite: no error")
	}
	pg := os.Getenv("BEDROCK_FLEET_TEST_POSTGRES_URL")
	if pg == "" {
		t.Skip("BEDROCK_FLEET_TEST_POSTGRES_URL is not set")
	}
	admin := openTest(t)
	if err := admin.SetupIAMUser(ctx, "Fleet-App; DROP"); err == nil || !strings.Contains(err.Error(), "lower-case") {
		t.Errorf("bad name: %v", err)
	}
	// Stand in for RDS's rds_iam role, then set up twice.
	for _, q := range []string{`DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'rds_iam') THEN CREATE ROLE rds_iam; END IF; END $$`,
		`DROP OWNED BY fleet_iam_test`, `DROP ROLE IF EXISTS fleet_iam_test`} {
		if _, err := admin.db.ExecContext(ctx, q); err != nil && !strings.Contains(err.Error(), "does not exist") {
			t.Fatal(q, err)
		}
	}
	for range 2 {
		if err := admin.SetupIAMUser(ctx, "fleet_iam_test"); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`DO $$ DECLARE t text; BEGIN FOR t IN SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tableowner = 'fleet_iam_test' LOOP EXECUTE format('ALTER TABLE public.%I OWNER TO %I', t, current_user); END LOOP; END $$`,
			`DROP OWNED BY fleet_iam_test`, `DROP ROLE fleet_iam_test`} {
			_, _ = admin.db.ExecContext(ctx, q)
		}
	})
	// Locally the role gets a password; on RDS the token stands in for it.
	if _, err := admin.db.ExecContext(ctx, `ALTER ROLE fleet_iam_test PASSWORD 'iam-token'`); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(pg)
	u.User = url.User("fleet_iam_test")
	var asked string
	app, err := OpenPostgres(u.String(), func(_ context.Context, host string, port uint16, user string) (string, error) {
		asked = fmt.Sprintf("%s:%d %s", host, port, user)
		return "iam-token", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close() }()
	if err := app.Migrate(ctx); err != nil {
		t.Fatalf("migrate as the IAM user: %v", err)
	}
	if err := app.Audit(ctx, AuditEvent{At: time.Now(), Event: "sign-in", Subject: "u"}); err != nil {
		t.Fatalf("write as the IAM user: %v", err)
	}
	if !strings.HasSuffix(asked, " fleet_iam_test") || !strings.Contains(asked, ":"+u.Port()) {
		t.Errorf("password asked for %q", asked)
	}
}

// destructiveAllowed lists the destructive migration statements that were reviewed: each one drops
// something no released version still reads (see "Schema changes" in design.md).
var destructiveAllowed = []string{
	"DROP TABLE IF EXISTS fleet_logout_hints",
}

// TestMigrateIsExpandOnly fails when Migrate drops, renames or retypes something without an entry in
// destructiveAllowed. Old and new replicas share the database during a rolling update, and a
// restored snapshot must still upgrade, so schema changes only add.
func TestMigrateIsExpandOnly(t *testing.T) {
	src, err := os.ReadFile("store.go")
	if err != nil {
		t.Fatal(err)
	}
	var body string
	for _, fn := range []string{"func (s *Store) Migrate(", "func (s *Store) addColumn("} {
		i := strings.Index(string(src), fn)
		if i < 0 {
			t.Fatalf("%s not found in store.go", fn)
		}
		end := strings.Index(string(src[i:]), "\n}\n")
		body += string(src[i : i+end])
	}
	if bad := destructiveSQL(body, destructiveAllowed); len(bad) > 0 {
		t.Errorf("Migrate has destructive statements; make the change expand-only, or review it and add it to destructiveAllowed: %q", bad)
	}
	if bad := destructiveSQL("`ALTER TABLE fleet_audit RENAME COLUMN ip TO addr`\n`DROP INDEX fleet_audit_at`", destructiveAllowed); len(bad) != 2 {
		t.Errorf("the guard missed a destructive statement: %q", bad)
	}
}

var destructive = regexp.MustCompile(`(?i)\b(DROP\s+(TABLE|COLUMN|INDEX|CONSTRAINT|VIEW)|RENAME\b|ALTER\s+COLUMN|TRUNCATE\b|DELETE\s+FROM)`)

// destructiveSQL returns the lines of src with a destructive statement that isn't allowed.
func destructiveSQL(src string, allowed []string) []string {
	var bad []string
	for _, line := range strings.Split(src, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "//") || !destructive.MatchString(line) {
			continue
		}
		if !slices.ContainsFunc(allowed, func(a string) bool { return strings.Contains(line, a) }) {
			bad = append(bad, line)
		}
	}
	return bad
}
