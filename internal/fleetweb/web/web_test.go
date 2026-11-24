package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/auth"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/ingest"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

var (
	now    = time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC)
	secret = []byte(strings.Repeat("s", 32))
	quiet  = slog.New(slog.NewTextHandler(io.Discard, nil))
)

type fakeData struct {
	snap *data.Snapshot
	err  error
}

func (f *fakeData) Current() *data.Snapshot { return f.snap }
func (f *fakeData) Err() error              { return f.err }

type fakeStore struct{ pingErr error }

func (f *fakeStore) Ping(context.Context) error { return f.pingErr }
func (f *fakeStore) AuditLog(context.Context, int) ([]store.AuditEvent, error) {
	return []store.AuditEvent{{At: now, Event: "sign-in", Email: "achen@example.com", Roles: "global"}}, nil
}

type fakeIngest struct{ st ingest.Status }

func (f fakeIngest) Status() ingest.Status { return f.st }

func snapshot() *data.Snapshot {
	rep := func(account, id, email string, spend float64) fleet.Report {
		yes := true
		return fleet.Report{Schema: 1, Account: account, ID: id, Region: "us-west-2", Version: "v1.2.0", Status: fleet.StatusActive,
			ReportedAt: now.Add(-time.Hour), Month: "2026-05", SpendUSD: spend, Users: fleet.Counts{Onboarded: 1, SetUp: 1},
			IncludeEmails: &yes, People: []fleet.Person{{Email: email, Kind: "sso", Product: "rancher", SetUp: true}}}
	}
	us := func(account, id string, spend float64) *usage.FleetUsage {
		return &usage.FleetUsage{Schema: 1, Account: account, ID: id, Month: "2026-05",
			Days:     []usage.FleetDay{{Date: "2026-05-19", ActiveUsers: 1, TrackedUSD: spend}},
			Products: []usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, Onboarded: 1, TrackedUSD: spend}}}
	}
	return &data.Snapshot{Generation: 1, LoadedAt: now, Updated: now.Add(-time.Hour),
		Reports: []fleet.Report{rep("111122223333", "a1", "achen@example.com", 10), rep("444455556666", "b1", "bsmith@example.com", 20)},
		Groups: []fleet.Group{{Name: "team-a", Members: []string{"111122223333"}, IdPGroups: []string{"idp-team-a"}},
			{Name: "team-b", Members: []string{"444455556666"}, IdPGroups: []string{"idp-team-b"}}},
		Usage: map[string]map[string]*usage.FleetUsage{"2026-05": {
			fleet.Key("111122223333", "a1"): us("111122223333", "a1", 10),
			fleet.Key("444455556666", "b1"): us("444455556666", "b1", 20)}},
		Problems: []string{"reports/999988887777/x.json: bad"}}
}

type app struct {
	srv  *httptest.Server
	data *fakeData
	st   *fakeStore
}

func newApp(t *testing.T) *app {
	t.Helper()
	a := &app{data: &fakeData{snap: snapshot()}, st: &fakeStore{}}
	au := newAuth(t, nil)
	s := &Server{Auth: au, Data: a.data, Store: a.st, GlobalIdP: []string{"idp-admins"}, Now: func() time.Time { return now }, Log: quiet,
		Ingest: fakeIngest{ingest.Status{Mode: ingest.ModePull, Queue: "https://sqs.us-west-2.amazonaws.com/111122223333/q", Reason: "denied", LastSyncError: "boom 111122223333"}}}
	a.srv = httptest.NewServer(s.Handler())
	t.Cleanup(a.srv.Close)
	return a
}

func newAuth(t *testing.T, dev []string) *auth.Auth {
	t.Helper()
	groups := []fleet.Group{{Name: "team-a", IdPGroups: []string{"idp-team-a"}}, {Name: "team-b", IdPGroups: []string{"idp-team-b"}}}
	au, err := auth.New(auth.Config{BaseURL: "http://127.0.0.1", SessionSecret: secret, Log: quiet, DevGroups: dev, Issuer: "https://idp.example.com", ClientID: "c",
		Authorize: func(g []string) ([]string, string) {
			rel := data.Relevant(g, []string{"idp-admins"}, groups)
			return rel, data.Resolve(rel, []string{"idp-admins"}, groups).Roles()
		}})
	if err != nil {
		t.Fatal(err)
	}
	return au
}

// signIn returns a session cookie for a developer in groups, sealed with the same secret.
func signIn(t *testing.T, groups ...string) *http.Cookie {
	t.Helper()
	mux := http.NewServeMux()
	newAuth(t, groups).Routes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/login", nil))
	for _, c := range rec.Result().Cookies() {
		if c.Name == "bedrock-fleet" {
			return c
		}
	}
	t.Fatalf("no session: %d %s", rec.Code, rec.Body)
	return nil
}

func (a *app) get(t *testing.T, path string, c *http.Cookie) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("GET", a.srv.URL+path, nil)
	if c != nil {
		req.AddCookie(c)
	}
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

func TestSignedOutRedirects(t *testing.T) {
	a := newApp(t)
	code, _, h := a.get(t, "/users?account=111122223333", nil)
	if code != http.StatusFound || h.Get("Location") != "/login?next="+url.QueryEscape("/users?account=111122223333") {
		t.Fatalf("got %d %q", code, h.Get("Location"))
	}
	if code, _, _ := a.get(t, "/signed-out", nil); code != 200 {
		t.Fatalf("signed-out: %d", code)
	}
}

func TestGlobalAdminSeesEverything(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	code, body, h := a.get(t, "/", c)
	if code != 200 || !strings.Contains(body, "111122223333") || !strings.Contains(body, "444455556666") || !strings.Contains(body, "999988887777") {
		t.Fatalf("got %d:\n%s", code, body)
	}
	if !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers: %v", h)
	}
	if code, body, _ := a.get(t, "/audit", c); code != 200 || !strings.Contains(body, "achen@example.com") {
		t.Errorf("audit: %d %s", code, body)
	}
}

func TestGroupAdminSeesOnlyTheirGroup(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-team-a", "idp-other")
	for _, path := range []string{"/", "/?format=csv", "/products", "/products?format=csv", "/days", "/months?format=csv", "/groups", "/groups?format=csv",
		"/users?account=111122223333"} {
		code, body, _ := a.get(t, path, c)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		for _, leak := range []string{"444455556666", "bsmith", "team-b", "999988887777", "20.00"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s shows %s:\n%s", path, leak, body)
			}
		}
	}
	for _, path := range []string{"/users?account=111122223333,444455556666", "/?account=444455556666&format=csv"} {
		code, body, _ := a.get(t, path, c)
		if code != 400 || !strings.Contains(body, "known accounts: 111122223333") || strings.Contains(body, "bsmith") || strings.Contains(body, "20.00") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	if code, body, _ := a.get(t, "/users?account=111122223333", c); code != 200 || !strings.Contains(body, "achen@example.com") {
		t.Errorf("own users: %d %s", code, body)
	}
	if code, body, _ := a.get(t, "/?group=team-b", c); code != 400 || strings.Contains(body, "444455556666") {
		t.Errorf("other group: %d %s", code, body)
	}
	if code, _, _ := a.get(t, "/audit", c); code != 403 {
		t.Errorf("audit: %d", code)
	}
}

func TestAccessFollowsTheCurrentGroups(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-team-a")
	snap := snapshot()
	snap.Groups[0].IdPGroups = []string{"idp-someone-else"}
	a.data.snap = snap
	if code, _, _ := a.get(t, "/", c); code != 403 {
		t.Fatalf("removed group: %d", code)
	}
}

func TestCSV(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	code, body, h := a.get(t, "/?format=csv&sort=onboarded", c)
	if code != 200 || h.Get("Content-Type") != "text/csv; charset=utf-8" || !strings.HasPrefix(body, "ACCOUNT,ID,REGION") {
		t.Fatalf("got %d %v\n%s", code, h, body)
	}
	if code, body, _ := a.get(t, "/users", c); code != 200 || strings.Contains(body, "@example.com") || !strings.Contains(body, "Enter an account") {
		t.Errorf("users without an account: %d %s", code, body)
	}
	if code, _, _ := a.get(t, "/users?account=111122223333&format=csv", c); code != 400 {
		t.Errorf("users csv: %d", code)
	}
	rec := httptest.NewRecorder()
	writeCSV(rec, "x.csv", result{CSVHeader: []string{"A", "B"}, CSVRows: [][]string{{"=cmd()", "-1.50"}}})
	if got := rec.Body.String(); got != "A,B\n'=cmd(),-1.50\n" {
		t.Errorf("csv injection: %q", got)
	}
}

func TestBadFilters(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	for _, path := range []string{"/?sort=name", "/products?month=2026-13", "/products?month=2027-01", "/months?months=99", "/products?product=nope", "/?account=12"} {
		if code, _, _ := a.get(t, path, c); code != 400 {
			t.Errorf("%s: %d", path, code)
		}
	}
}

func TestHealth(t *testing.T) {
	a := newApp(t)
	a.st.pingErr = errors.New("dial tcp db.internal:5432")
	a.data.err = errors.New("db down")
	code, body, _ := a.get(t, "/healthz", nil)
	var h Health
	if err := json.Unmarshal([]byte(body), &h); err != nil || code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if h.Status != "degraded" || h.Ingest.Mode != ingest.ModePull || !h.Ingest.Fallback || len(h.Errors) != 3 {
		t.Errorf("got %+v", h)
	}
	for _, leak := range []string{"111122223333", "db.internal", "sqs."} {
		if strings.Contains(body, leak) {
			t.Errorf("health shows %s: %s", leak, body)
		}
	}
	if code, _, _ := a.get(t, "/readyz", nil); code != 200 {
		t.Errorf("ready: %d", code)
	}
	a.data.snap = nil
	if code, _, _ := a.get(t, "/readyz", nil); code != 503 {
		t.Errorf("not ready: %d", code)
	}
}

func TestLogoutNeedsCSRF(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	_, body, _ := a.get(t, "/", c)
	i := strings.Index(body, `name="csrf" value="`)
	tok := body[i+len(`name="csrf" value="`):]
	tok = tok[:strings.IndexByte(tok, '"')]
	post := func(form url.Values) int {
		req, _ := http.NewRequest("POST", a.srv.URL+"/logout", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(c)
		res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if code := post(url.Values{"csrf": {"wrong"}}); code != 403 {
		t.Errorf("bad token: %d", code)
	}
	if code := post(url.Values{"csrf": {tok}}); code != http.StatusSeeOther {
		t.Errorf("good token: %d", code)
	}
}
