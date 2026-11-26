package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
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
	for i, ev := range []string{"sign-in", "denied"} {
		if err := s.Audit(ctx, AuditEvent{At: t0.Add(time.Duration(i) * time.Minute), Event: ev, Subject: "s", Email: "achen@example.com", Roles: "global", Remote: "127.0.0.1"}); err != nil {
			t.Fatal(err)
		}
	}
	log, err := s.AuditLog(ctx, 10)
	if err != nil || len(log) != 2 || log[0].Event != "denied" || log[1].Email != "achen@example.com" {
		t.Fatalf("audit log = %+v, %v", log, err)
	}
}

func TestLogoutHints(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.PutLogoutHint(ctx, "a", "old", now.Add(time.Hour)))
	must(s.PutLogoutHint(ctx, "a", "new", now.Add(2*time.Hour)))
	must(s.PutLogoutHint(ctx, "b", "b", now.Add(time.Hour)))
	must(s.PutLogoutHint(ctx, "gone", "x", now.Add(-time.Second)))
	must(s.PutLogoutHint(ctx, "late", "y", now.Add(-time.Second)))

	if h, err := s.TakeLogoutHint(ctx, "a", now); err != nil || h != "new" {
		t.Fatalf("take a = %q, %v; want the replaced hint", h, err)
	}
	if h, err := s.TakeLogoutHint(ctx, "a", now); err != nil || h != "" {
		t.Fatalf("second take a = %q, %v; want none", h, err)
	}
	if h, err := s.TakeLogoutHint(ctx, "late", now); err != nil || h != "" {
		t.Fatalf("take expired = %q, %v; want none", h, err)
	}
	if n, err := s.DeleteExpiredLogoutHints(ctx, now); err != nil || n != 1 {
		t.Fatalf("delete expired = %d, %v; want 1 (gone)", n, err)
	}
	must(s.DeleteLogoutHint(ctx, "b"))
	if h, err := s.TakeLogoutHint(ctx, "b", now); err != nil || h != "" {
		t.Fatalf("take deleted = %q, %v", h, err)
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
