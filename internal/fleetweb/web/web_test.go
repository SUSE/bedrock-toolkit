package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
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

// fakeStore has n sign-ins (1 unless set), the first one achen's, and keeps the last filter asked for.
type fakeStore struct {
	pingErr error
	n       int
	filter  store.AuditFilter
}

func (f *fakeStore) Ping(context.Context) error { return f.pingErr }
func (f *fakeStore) AuditLog(_ context.Context, af store.AuditFilter) ([]store.AuditEvent, error) {
	f.filter = af
	var out []store.AuditEvent
	for i := af.Offset; i < max(f.n, 1) && len(out) < af.Limit; i++ {
		out = append(out, store.AuditEvent{At: now.Add(-time.Duration(i) * time.Minute), Event: "sign-in", Email: "achen@example.com",
			Roles: "global", IP: "203.0.113.7", Remote: "10.0.0.2:5555 (forwarded for 203.0.113.7)"})
	}
	return out, nil
}
func (f *fakeStore) AuditOptions(context.Context) ([]string, []string, error) {
	return []string{"denied", "sign-in"}, []string{"achen@example.com", "mallory@example.com"}, nil
}
func (f *fakeStore) LastSignIns(context.Context) ([]store.AuditEvent, error) {
	return []store.AuditEvent{{At: now, Event: "sign-in", Email: "achen@example.com", Roles: "global"},
		{At: now.Add(-time.Hour), Event: "denied", Email: "mallory@example.com", Roles: "none"}}, nil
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
	us := func(account, id, month string, spend float64) *usage.FleetUsage {
		p := usage.FleetProduct{Product: "rancher", ActiveUsers: 1, Onboarded: 1, TrackedUSD: spend,
			Regions: []usage.FleetSlice{{Key: "us-east-1", ActiveUsers: 1, TrackedUSD: spend}},
			Models:  []usage.FleetSlice{{Key: "claude-sonnet-4", ActiveUsers: 1, TrackedUSD: spend}}}
		return &usage.FleetUsage{Schema: 1, Account: account, ID: id, Month: month, AsOf: now.Add(-2 * time.Hour).Format(time.RFC3339),
			Days:     []usage.FleetDay{{Date: month + "-02", ActiveUsers: 1, TrackedUSD: spend, Products: []usage.FleetProduct{p}}},
			Products: []usage.FleetProduct{p}}
	}
	return &data.Snapshot{Generation: 1, LoadedAt: now, Updated: now.Add(-time.Hour),
		Reports: []fleet.Report{rep("111122223333", "a1", "achen@example.com", 10), rep("444455556666", "b1", "bsmith@example.com", 20)},
		Groups: []fleet.Group{{Name: "team-a", Members: []string{"111122223333"}, IdPGroups: []string{"idp-team-a"}},
			{Name: "team-b", Members: []string{"444455556666"}, IdPGroups: []string{"idp-team-b"}}},
		Accounts: []fleet.AccountAdmin{{Account: "444455556666", IdPGroups: []string{"idp-acct-b"},
			Setups: map[string]fleet.SetupAdmins{"b1": {IdPGroups: []string{"idp-setup-b1"}}}}},
		Usage: map[string]map[string]*usage.FleetUsage{
			"2026-05": {
				fleet.Key("111122223333", "a1"): us("111122223333", "a1", "2026-05", 10),
				fleet.Key("444455556666", "b1"): us("444455556666", "b1", "2026-05", 20)},
			"2026-04": {
				fleet.Key("111122223333", "a1"): us("111122223333", "a1", "2026-04", 8)}},
		Problems: []string{"reports/999988887777/x.json: bad"}}
}

type app struct {
	srv  *httptest.Server
	data *fakeData
	st   *fakeStore
}

func newApp(t *testing.T, opts ...func(*Server)) *app {
	t.Helper()
	a := &app{data: &fakeData{snap: snapshot()}, st: &fakeStore{}}
	au := newAuth(t, nil)
	s := &Server{Auth: au, Data: a.data, Store: a.st, GlobalIdP: []string{"idp-admins"}, Now: func() time.Time { return now }, Log: quiet,
		Ingest: fakeIngest{ingest.Status{Mode: ingest.ModePull, Queue: "https://sqs.us-west-2.amazonaws.com/111122223333/q", Reason: "denied", LastSyncError: "boom 111122223333"}}}
	for _, o := range opts {
		o(s)
	}
	a.srv = httptest.NewServer(s.Handler())
	t.Cleanup(a.srv.Close)
	return a
}

func newAuth(t *testing.T, dev []string) *auth.Auth {
	t.Helper()
	groups := []fleet.Group{{Name: "team-a", IdPGroups: []string{"idp-team-a"}}, {Name: "team-b", IdPGroups: []string{"idp-team-b"}}}
	accounts := snapshot().Accounts
	au, err := auth.New(auth.Config{BaseURL: "http://127.0.0.1", SessionSecret: secret, Log: quiet, DevGroups: dev, Issuer: "https://idp.example.com", ClientID: "c",
		Authorize: func(g []string) ([]string, string) {
			rel := data.Relevant(g, []string{"idp-admins"}, groups, accounts)
			a := data.Resolve(rel, []string{"idp-admins"}, groups, accounts)
			if !a.Any() {
				return nil, ""
			}
			return rel, a.Roles()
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
	code, body, h := a.get(t, "/setups", c)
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
	for _, path := range []string{"/", "/api/dashboard", "/?compare=2026-04", "/setups", "/setups?format=csv", "/setups/111122223333/a1",
		"/api/setups/111122223333/a1", "/regions", "/models?format=csv", "/products", "/products?format=csv", "/spend", "/spend?by=month&format=csv", "/groups", "/groups?format=csv",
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
	for _, path := range []string{"/users?account=111122223333,444455556666", "/setups?account=444455556666&format=csv"} {
		code, body, _ := a.get(t, path, c)
		if code != 400 || !strings.Contains(body, "known accounts: 111122223333") || strings.Contains(body, "bsmith") || strings.Contains(body, "20.00") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	if code, body, _ := a.get(t, "/users?account=111122223333", c); code != 200 || !strings.Contains(body, "achen@example.com") {
		t.Errorf("own users: %d %s", code, body)
	}
	for _, path := range []string{"/setups?group=team-b", "/?group=team-b", "/api/dashboard?group=team-b"} {
		if code, body, _ := a.get(t, path, c); code != 400 || strings.Contains(body, "444455556666") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	for _, path := range []string{"/setups/444455556666/b1", "/api/setups/444455556666/b1"} {
		if code, body, _ := a.get(t, path, c); code != 404 || strings.Contains(body, "bsmith") || strings.Contains(body, "20.00") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	for _, path := range []string{"/audit", "/access"} {
		if code, _, _ := a.get(t, path, c); code != 403 {
			t.Errorf("%s: %d", path, code)
		}
	}
}

func TestDashboardGroupsColumnNeedsGroupScope(t *testing.T) {
	a := newApp(t)
	const col = `<th class="sortable">Groups</th>`
	for idp, want := range map[string]bool{"idp-admins": true, "idp-team-a": true, "idp-acct-b": false, "idp-setup-b1": false} {
		_, body, _ := a.get(t, "/", signIn(t, idp))
		if !strings.Contains(body, `id="setups"`) || strings.Contains(body, col) != want {
			t.Errorf("%s: Groups column shown = %v, want %v", idp, !want, want)
		}
	}
}

func TestAccountAdminSeesOnlyTheirAccount(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-acct-b")
	for _, path := range []string{"/", "/api/dashboard", "/?compare=2026-04", "/setups", "/setups?format=csv", "/setups/444455556666/b1",
		"/api/setups/444455556666/b1", "/regions", "/models?format=csv", "/products", "/products?format=csv", "/spend", "/spend?by=month&format=csv",
		"/users", "/users?account=444455556666", "/api/search"} {
		code, body, _ := a.get(t, path, c)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		for _, leak := range []string{"111122223333", "achen", "team-a", "team-b", "999988887777", "10.00", `href="/groups"`, `href="/access"`} {
			if i := strings.Index(body, leak); i >= 0 {
				t.Errorf("%s shows %s: %q", path, leak, body[max(0, i-80):min(len(body), i+40)])
			}
		}
	}
	if _, body, _ := a.get(t, "/users", c); !strings.Contains(body, "bsmith@example.com") {
		t.Errorf("own users missing:\n%s", body)
	}
	_, body, _ := a.get(t, "/setups", c)
	for _, want := range []string{`<span class="role">Account admin: 444455556666</span>`, `<span aria-hidden="true">Account admin: 444455556666</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q", want)
		}
	}
	if strings.Contains(body, `name="account"`) || strings.Contains(body, `name="group"`) {
		t.Errorf("the lone Account filter or a Group filter is shown")
	}
	for _, path := range []string{"/setups?account=111122223333", "/users?account=111122223333&format=csv", "/api/dashboard?group=team-b", "/?group=team-a"} {
		if code, body, _ := a.get(t, path, c); code != 400 || strings.Contains(body, "achen") || strings.Contains(body, "10.00") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	for _, path := range []string{"/setups/111122223333/a1", "/api/setups/111122223333/a1"} {
		if code, body, _ := a.get(t, path, c); code != 404 || strings.Contains(body, "achen") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	for _, path := range []string{"/groups", "/groups?format=csv", "/audit", "/access"} {
		if code, _, _ := a.get(t, path, c); code != 403 {
			t.Errorf("%s: %d", path, code)
		}
	}

	// A group admin who is also an account admin sees the union, and keeps the Groups page.
	both := signIn(t, "idp-team-a", "idp-acct-b")
	_, body, _ = a.get(t, "/setups", both)
	for _, want := range []string{"111122223333", "444455556666", `href="/groups"`, "Group: team-a &#43;1", "Group admin: team-a · Account admin: 444455556666", `name="account"`} {
		if !strings.Contains(body, want) {
			t.Errorf("union: no %q", want)
		}
	}
	if code, body, _ := a.get(t, "/groups", both); code != 200 || strings.Contains(body, "team-b") {
		t.Errorf("union /groups: %d", code)
	}
}

func TestSetupAdminSeesOnlyTheirSetup(t *testing.T) {
	a := newApp(t)
	// A sibling setup in the same account, with its own user and spend.
	sib := a.data.snap.Reports[1]
	sib.ID, sib.SpendUSD, sib.People = "sibz", 33, []fleet.Person{{Email: "csibling@example.com", Kind: "sso", Product: "rancher", SetUp: true}}
	a.data.snap.Reports = append(a.data.snap.Reports, sib)
	u := *a.data.snap.Usage["2026-05"][fleet.Key("444455556666", "b1")]
	u.ID = "sibz"
	a.data.snap.Usage["2026-05"][fleet.Key("444455556666", "sibz")] = &u

	acct := signIn(t, "idp-acct-b")
	if _, body, _ := a.get(t, "/users", acct); !strings.Contains(body, "csibling@example.com") || !strings.Contains(body, "bsmith@example.com") {
		t.Fatalf("the account admin sees every setup of the account")
	}
	c := signIn(t, "idp-setup-b1")
	for _, path := range []string{"/", "/api/dashboard", "/setups", "/setups?all=1&format=csv", "/setups/444455556666/b1", "/products", "/regions",
		"/models?format=csv", "/spend", "/spend?by=month&format=csv", "/users", "/users?account=444455556666", "/api/search"} {
		code, body, _ := a.get(t, path, c)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		for _, leak := range []string{"sibz", "csibling", "33.00", "53.00", "111122223333", "achen", "team-b"} {
			if i := strings.Index(body, leak); i >= 0 {
				t.Errorf("%s shows %s: %q", path, leak, body[max(0, i-80):min(len(body), i+40)])
			}
		}
	}
	_, body, _ := a.get(t, "/setups", c)
	if !strings.Contains(body, "Account admin: 444455556666/b1") || !strings.Contains(body, `href="/setups/444455556666/b1"`) {
		t.Errorf("no per-setup scope label")
	}
	for _, path := range []string{"/setups?id=sibz", "/users?id=sibz", "/setups?account=111122223333"} {
		if code, body, _ := a.get(t, path, c); code != 400 || strings.Contains(body, "csibling") || strings.Contains(body, "33.00") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	for _, path := range []string{"/setups/444455556666/sibz", "/api/setups/444455556666/sibz"} {
		if code, body, _ := a.get(t, path, c); code != 404 || strings.Contains(body, "csibling") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
}

func TestAccountAdminNames(t *testing.T) {
	a := newApp(t, func(s *Server) { s.AccountNames = map[string]string{"111122223333": "platform"} })
	a.data.snap.Accounts = []fleet.AccountAdmin{{Account: "444455556666", Name: "eu-products", IdPGroups: []string{"idp-acct-b"},
		Setups: map[string]fleet.SetupAdmins{"b1": {IdPGroups: []string{"idp-setup-b1"}}}},
		{Account: "111122223333", Name: "ignored", IdPGroups: []string{"idp-x"}}}
	_, body, _ := a.get(t, "/setups", signIn(t, "idp-admins"))
	if !strings.Contains(body, "eu-products (444455556666)") || !strings.Contains(body, "platform (111122223333)") || strings.Contains(body, "ignored") {
		t.Errorf("names: the mapping's name, unless account_names has one")
	}
	_, body, _ = a.get(t, "/access", signIn(t, "idp-admins"))
	if !strings.Contains(body, `id="access-accounts"`) || !strings.Contains(body, "<code title=\"idp-acct-b\">idp-acct-b</code>") ||
		!strings.Contains(body, "<code title=\"idp-setup-b1\">idp-setup-b1</code>") {
		t.Errorf("/access lacks the account admins")
	}
	_, body, _ = a.get(t, "/setups", signIn(t, "idp-acct-b"))
	if !strings.Contains(body, "Account admin: eu-products") {
		t.Errorf("the chip doesn't use the name")
	}
}

func TestSidebarAccount(t *testing.T) {
	a := newApp(t, func(s *Server) { s.Version = "v9.9.9" })
	for _, c := range []struct {
		groups []string
		role   string
	}{{[]string{"idp-admins"}, "Global admin"}, {[]string{"idp-team-a", "idp-team-b"}, "Group admin: team-a, team-b"}} {
		_, body, _ := a.get(t, "/products", signIn(t, c.groups...))
		side := body[strings.Index(body, `<section class="acct"`):strings.Index(body, "</aside>")]
		for _, want := range []string{`<span class="role">` + c.role + "</span>", "Not updating · ", "The last sync of the reports bucket failed", `<details class="menu-wrap" id="acct-menu">`, `data-theme-pick="system"`, "Version v9.9.9", `action="/logout"`} {
			if !strings.Contains(side, want) {
				t.Errorf("%v: no %q in\n%s", c.groups, want, side)
			}
		}
		if strings.Contains(body, "Last report received") || strings.Contains(body, `class="who"`) {
			t.Errorf("%v: freshness or account shown twice", c.groups)
		}
	}
	a = newApp(t, func(s *Server) { s.Ingest = nil })
	if _, body, _ := a.get(t, "/products", signIn(t, "idp-admins")); strings.Contains(body, "Not updating") || !strings.Contains(body, "Updated ") {
		t.Errorf("fresh data marked stale")
	}
}

func TestNoticesOneWay(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	for _, path := range []string{"/", "/setups", "/setups/111122223333/a1", "/groups", "/products", "/regions", "/models", "/spend?by=day", "/spend?by=month",
		"/users", "/users?account=111122223333", "/access", "/audit", "/setups?month=1999-01"} {
		_, body, _ := a.get(t, path, c)
		_, main, ok := strings.Cut(body, "<main")
		if !ok {
			t.Fatalf("%s: no main", path)
		}
		if strings.Contains(main, `class="notes"`) || strings.Contains(main, `<p class="hint">`) {
			t.Errorf("%s: a footnote outside the notice component", path)
		}
		// Notices come after the title bar and its filters, before the first table.
		if n := strings.Index(main, `<div class="notices">`); n >= 0 {
			if f := strings.Index(main, `class="titlebar"`); f > n {
				t.Errorf("%s: notices above the title bar", path)
			}
			if tb := strings.Index(main, "<table"); tb >= 0 && tb < n {
				t.Errorf("%s: notices below a table", path)
			}
		}
	}
	_, body, _ := a.get(t, "/setups?month=1999-01", c)
	if !strings.Contains(body, `<div class="notice error" role="alert">`) {
		t.Errorf("bad month: no error notice")
	}
	_, body, _ = a.get(t, "/users", c)
	if !strings.Contains(body, `<div class="notice info" role="status">`) || !strings.Contains(body, "Pick an account") {
		t.Errorf("users: no info notice")
	}
	_, body, _ = a.get(t, "/groups", c)
	for _, want := range []string{`aria-label="About Spend (USD)" aria-describedby="help-`, `class="tiptext" role="tooltip" id="help-`, "a setup in two groups counts in both"} {
		if !strings.Contains(body, want) {
			t.Errorf("groups: no %q", want)
		}
	}
	if strings.Contains(body, "SETUPS, ONBOARDED") {
		t.Errorf("groups: the CLI's column names in the help")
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

func TestSetupsHideRemoved(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	old := snap.Reports[1]
	old.ID, old.Status, old.Month, old.MovedTo = "old", fleet.StatusMoved, "2026-04", "111122223333/a1"
	gone := old
	gone.ID, gone.Status, gone.MovedTo = "gone", fleet.StatusUninstalled, ""
	recent := gone
	recent.ID, recent.Month = "recent", "2026-05"
	snap.Reports = append(snap.Reports, old, gone, recent)
	a.data.snap = snap
	c := signIn(t, "idp-admins")
	_, page, _ := a.get(t, "/setups", c)
	body := mainTable(page)
	if strings.Contains(body, ">old<") || strings.Contains(body, ">gone<") || !strings.Contains(body, ">recent<") ||
		!strings.Contains(page, `<div class="notice info" role="status">`) ||
		!strings.Contains(page, "2 uninstalled or moved setups from earlier months are hidden. Tick Show removed setups") {
		t.Fatalf("hidden:\n%s", body)
	}
	_, page, _ = a.get(t, "/setups?all=1", c)
	body = mainTable(page)
	if !strings.Contains(body, ">old<") || !strings.Contains(body, "moved to 111122223333/a1") || strings.Contains(page, "are hidden") {
		t.Fatalf("all:\n%s", body)
	}
	if _, body, _ = a.get(t, "/", c); strings.Contains(body, "/444455556666/old") || !strings.Contains(body, "/444455556666/recent") {
		t.Fatalf("dashboard:\n%s", body)
	}
}

func TestCSV(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	code, body, h := a.get(t, "/setups?format=csv&sort=onboarded", c)
	if code != 200 || h.Get("Content-Type") != "text/csv; charset=utf-8" || !strings.HasPrefix(body, "ACCOUNT,ID,REGION") {
		t.Fatalf("got %d %v\n%s", code, h, body)
	}
	if code, body, _ := a.get(t, "/users", c); code != 200 || strings.Contains(body, "@example.com") || !strings.Contains(body, "Pick an account") {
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

func TestAccountNames(t *testing.T) {
	a := newApp(t, func(s *Server) { s.AccountNames = map[string]string{"111122223333": "Production"} })
	c := signIn(t, "idp-admins")
	for _, path := range []string{"/", "/setups", "/setups/111122223333/a1", "/access"} {
		if code, body, _ := a.get(t, path, c); code != 200 || !strings.Contains(body, "Production (111122223333") {
			t.Errorf("%s: %d, no name", path, code)
		}
	}
	if _, body, _ := a.get(t, "/setups?format=csv", c); !strings.HasPrefix(body, "NAME,ACCOUNT,ID") || !strings.Contains(body, "\nProduction,111122223333,a1,") ||
		!strings.Contains(body, "\n,444455556666,b1,") {
		t.Errorf("csv:\n%s", body)
	}
	if _, body, _ := a.get(t, "/users?account=111122223333", c); !strings.Contains(body, ">Production<") {
		t.Errorf("users: no name column")
	}
	if _, body, _ := a.get(t, "/api/dashboard", c); !strings.Contains(body, `"account_name":"Production"`) {
		t.Errorf("api: %s", body)
	}
}

func TestBadFilters(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	for _, path := range []string{"/products?month=2026-13", "/products?month=2027-01", "/spend?by=month&months=99", "/spend?by=week", "/products?product=nope",
		"/setups?account=12", "/?month=2026-13", "/?month=2027-01", "/?compare=2026-05", "/?call_region=nowhere",
		"/?compare=2026-01&compare=2026-02&compare=2026-03&compare=2026-04&compare=2025-01&compare=2025-02&compare=2025-03&compare=2025-04&compare=2025-05&compare=2025-06&compare=2025-07&compare=2025-08&compare=2025-09",
		"/api/dashboard?month=2026-13"} {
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

func TestDashboardAndSetup(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	code, body, h := a.get(t, "/", c)
	if code != 200 || !strings.Contains(body, `id="dash-data"`) || !strings.Contains(body, "/setups/444455556666/b1") || !strings.Contains(body, "$30") {
		t.Fatalf("dashboard: %d\n%s", code, body)
	}
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self';") || strings.Contains(csp, "unsafe") {
		t.Errorf("csp: %s", csp)
	}
	code, body, h = a.get(t, "/api/dashboard?compare=none", c)
	var d struct {
		Summary fleet.Summary
		Setups  []json.RawMessage
	}
	if code != 200 || h.Get("Content-Type") != "application/json" || json.Unmarshal([]byte(body), &d) != nil ||
		d.Summary.SpendUSD != 30 || len(d.Setups) != 2 || d.Summary.Compare != "" {
		t.Fatalf("api: %d %v %s", code, h, body)
	}
	code, body, _ = a.get(t, "/setups/111122223333/a1", c)
	if code != 200 || !strings.Contains(body, "achen@example.com") || !strings.Contains(body, `id="setup-data"`) || strings.Contains(body, "bsmith") {
		t.Fatalf("setup: %d\n%s", code, body)
	}
	for _, path := range []string{"/?compare=2026-04&compare=2026-03", "/?compare=none&product=rancher&call_region=us-east-1", "/?month=2026-04",
		"/setups/111122223333/a1?compare=2026-04", "/setups/444455556666/b1", "/regions", "/models", "/groups", "/products", "/spend", "/spend?by=month", "/audit"} {
		if code, body, _ := a.get(t, path, c); code != 200 {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	if code, _, _ := a.get(t, "/setups/111122223333/nope", c); code != 404 {
		t.Errorf("unknown setup: %d", code)
	}
	if code, body, _ := a.get(t, "/access", c); code != 200 || !strings.Contains(body, "idp-team-b") || !strings.Contains(body, "achen@example.com") {
		t.Errorf("access: %d %s", code, body)
	}
	// The API answers JSON, not a redirect, when signed out.
	if code, body, _ := a.get(t, "/api/dashboard", nil); code != 401 || !strings.HasPrefix(body, "{") {
		t.Errorf("api signed out: %d %s", code, body)
	}
}

func TestStaticFiles(t *testing.T) {
	a := newApp(t)
	b, err := assets.ReadFile("static/vendor/echarts/echarts.min.js")
	if err != nil {
		t.Fatal(err)
	}
	// The pinned Apache ECharts 5.5.1 release; update this with the file.
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != "e84270bd0cd5bdf60fefc26d00c2a391cb2e81f4d26a7a9ee16185a54773a3cf" {
		t.Errorf("echarts.min.js changed: %x", sum)
	}
	srv := &Server{}
	_ = srv.Handler()
	url := srv.asset("app.js")
	req, _ := http.NewRequest("GET", a.srv.URL+url, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Encoding") != "gzip" || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("hashed: %d %v", res.StatusCode, res.Header)
	}
	code, _, h := a.get(t, "/static/app.js?h=stale", nil)
	if code != 200 || h.Get("Cache-Control") != "no-cache" {
		t.Errorf("stale hash: %d %v", code, h)
	}
	req, _ = http.NewRequest("GET", a.srv.URL+"/static/app.js", nil)
	req.Header.Set("If-None-Match", h.Get("ETag"))
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusNotModified {
		t.Errorf("etag: %v %v", res, err)
	} else {
		_ = res.Body.Close()
	}
	if code, _, _ := a.get(t, "/static/nope.js", nil); code != 404 {
		t.Errorf("unknown: %d", code)
	}
}

// bedrock-admin must not carry the web app, nor its 1 MB of ECharts.
func TestAdminDoesNotImportTheWebApp(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	out, err := exec.Command(gobin, "list", "-deps", "github.com/SUSE/bedrock-toolkit/cmd/bedrock-admin").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "internal/fleetweb") {
		t.Error("cmd/bedrock-admin imports internal/fleetweb")
	}
}

type noHints struct{}

func (noHints) PutLogoutHint(context.Context, string, string, time.Time) error { return nil }
func (noHints) TakeLogoutHint(context.Context, string, time.Time) (string, error) {
	return "", nil
}
func (noHints) DeleteLogoutHint(context.Context, string) error { return nil }
func (noHints) DeleteExpiredLogoutHints(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func TestIdPLogoutPages(t *testing.T) {
	plain := newApp(t)
	_, body, h := plain.get(t, "/signed-out", nil)
	if !strings.Contains(h.Get("Content-Security-Policy"), "form-action 'self';") || !strings.Contains(body, "may still have you signed in") {
		t.Fatalf("without the option: %s\n%s", h.Get("Content-Security-Policy"), body)
	}
	au, err := auth.New(auth.Config{BaseURL: "http://127.0.0.1", SessionSecret: secret, Log: quiet, Issuer: "https://idp.example.com/realms/r", ClientID: "c",
		IdPLogout: true, LogoutHints: noHints{}, Authorize: func([]string) ([]string, string) { return nil, "" }})
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(t, func(s *Server) { s.Auth = au })
	_, body, h = a.get(t, "/signed-out", nil)
	// Browsers apply form-action to the Sign out form's redirect to the IdP.
	if !strings.Contains(h.Get("Content-Security-Policy"), "form-action 'self' https://idp.example.com;") || !strings.Contains(body, "and of your identity provider") {
		t.Fatalf("with the option: %s\n%s", h.Get("Content-Security-Policy"), body)
	}
	_, body, _ = a.get(t, "/signed-out?idp=unavailable", nil)
	if !strings.Contains(body, "couldn&#39;t be asked to sign you out") || strings.Contains(body, "and of your identity provider") {
		t.Fatalf("IdP unavailable:\n%s", body)
	}
}

func TestSpendOverTime(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	// The old pages redirect with their query, so bookmarks and CSV scripts keep working.
	for path, want := range map[string]string{
		"/days":                          "/spend?by=day",
		"/months?format=csv&product=p1":  "/spend?by=month&format=csv&product=p1",
		"/days?month=2026-04&group=team": "/spend?by=day&group=team&month=2026-04",
	} {
		code, _, h := a.get(t, path, c)
		if code != http.StatusMovedPermanently || h.Get("Location") != want {
			t.Errorf("%s: %d to %q, want 301 to %q", path, code, h.Get("Location"), want)
		}
	}
	for by, chart := range map[string]string{"day": `data-chart="spend"`, "month": `data-chart="trend"`} {
		code, body, _ := a.get(t, "/spend?by="+by, c)
		if code != http.StatusOK {
			t.Fatalf("by=%s: %d", by, code)
		}
		for _, want := range []string{chart, `id="spend-data"`, `href="/spend" title="Spend" aria-current="page"`, "<title>Spend over time",
			`<input type="hidden" name="by" value="` + by + `">`, `aria-current="page">` + map[string]string{"day": "Day", "month": "Month"}[by] + `</a>`} {
			if !strings.Contains(body, want) {
				t.Errorf("by=%s: no %s", by, want)
			}
		}
		// Header sort links stay on the page and its view.
		if !strings.Contains(body, `class="sorter" href="/spend?by=`+by+`&amp;`) {
			t.Errorf("by=%s: sort links leave the view", by)
		}
	}
	if _, body, _ := a.get(t, "/spend", c); !strings.Contains(body, `name="by" value="day"`) {
		t.Error("/spend: want the day view by default")
	}
	if code, _, _ := a.get(t, "/spend?by=week", c); code != http.StatusBadRequest {
		t.Errorf("by=week: %d, want 400", code)
	}
}

func TestGroupFilterAndCells(t *testing.T) {
	a := newApp(t)
	for _, c := range []struct {
		groups []string
		path   string
		want   bool
	}{
		{[]string{"idp-admins"}, "/", true},
		{[]string{"idp-admins"}, "/setups", true},
		{[]string{"idp-team-a"}, "/", false},
		{[]string{"idp-team-a"}, "/setups?group=team-a", false},
		{[]string{"idp-team-a", "idp-team-b"}, "/setups", true},
	} {
		code, page, _ := a.get(t, c.path, signIn(t, c.groups...))
		if code != http.StatusOK || strings.Contains(page, `<select name="group">`) != c.want {
			t.Errorf("%v %s: %d, group filter shown %v, want %v", c.groups, c.path, code, !c.want, c.want)
		}
	}
	_, page, _ := a.get(t, "/groups", signIn(t, "idp-admins"))
	if !strings.Contains(page, `<td class="num">$20.00</td>`) || !strings.Contains(page, `<td class="key" title="team-b">team-b</td>`) {
		t.Errorf("/groups spend not as currency or group not a key cell:\n%s", page)
	}
	_, page, _ = a.get(t, "/setups", signIn(t, "idp-admins"))
	if !strings.Contains(page, `<td class="key" title="a1 · `) {
		t.Error("/setups: setup ID not a key cell")
	}
}

func TestAuditPage(t *testing.T) {
	a := newApp(t, func(s *Server) { s.AuditRetention = 30 * 24 * time.Hour })
	a.st.n = 250
	c := signIn(t, "idp-admins")
	code, body, _ := a.get(t, "/audit?event=sign-in&role=group&person=achen@example.com&from=2026-05-01&to=2026-05-02&page=2", c)
	f := a.st.filter
	if code != 200 || f.Event != "sign-in" || f.Role != "group" || f.Email != "achen@example.com" || f.Offset != 100 || f.Limit != 101 ||
		!f.From.Equal(time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)) || !f.To.Equal(time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%d, filter %+v", code, f)
	}
	for _, want := range []string{"Kept for 30 days", "Showing 101–200", `rel="prev"`, `rel="next"`, "page=3",
		`<option value="group" selected>Group admin</option>`, `title="10.0.0.2:5555 (forwarded for 203.0.113.7)">203.0.113.7</td>`,
		`type="date" name="to" value="2026-05-02"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page 2 lacks %q", want)
		}
	}
	if strings.Contains(body, "page=1") {
		t.Error("page 1's link has a page parameter")
	}
	if _, body, _ := a.get(t, "/audit?page=3", c); strings.Contains(body, `rel="next"`) || !strings.Contains(body, "Showing 201–250") {
		t.Error("the last page has a next link")
	}
	for _, path := range []string{"/audit?event=nope", "/audit?role=admin", "/audit?from=May", "/audit?from=2026-05-03&to=2026-05-01", "/audit?page=0"} {
		if code, body, _ := a.get(t, path, c); code != 400 || !strings.Contains(body, `class="notice error"`) {
			t.Errorf("%s: %d", path, code)
		}
	}
	_, body, _ = a.get(t, "/access", c)
	for _, want := range []string{`href="/audit?person=mallory%40example.com">View sign-ins`, "denied</span>", "signed in</span>"} {
		if !strings.Contains(body, want) {
			t.Errorf("/access lacks %q", want)
		}
	}
	if strings.Contains(body, "Recent sign-ins") {
		t.Error("/access still lists recent sign-ins")
	}
}
