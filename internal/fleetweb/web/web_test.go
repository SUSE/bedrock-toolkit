package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/auth"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/ingest"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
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
		Groups: []fleet.Group{{Name: "team-a", Members: []string{"111122223333"}, Readers: []string{role("*idp-team-a*")}},
			{Name: "team-b", Members: []string{"444455556666"}, Readers: []string{role("*idp-team-b*")}}},
		Accounts: []fleet.AccountAdmin{{Account: "444455556666", Roles: []string{role("*idp-acct-b*")},
			Setups: map[string]fleet.SetupAdmins{"b1": {Roles: []string{role("*idp-setup-b1*")}}}}},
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
	s := &Server{Auth: au, Data: a.data, Store: a.st, GlobalRoles: globalRoles, Now: func() time.Time { return now }, Log: quiet,
		Ingest: fakeIngest{ingest.Status{Mode: ingest.ModePull, Queue: "https://sqs.us-west-2.amazonaws.com/111122223333/q", Reason: "denied", LastSyncError: "boom 111122223333"}}}
	for _, o := range opts {
		o(s)
	}
	a.srv = httptest.NewServer(s.Handler())
	t.Cleanup(a.srv.Close)
	return a
}

// testAccount holds the test callers' roles; role is a role mapping in it.
const testAccount = "444455556666"

func role(name string) string { return "arn:aws:iam::" + testAccount + ":role/" + name }

var globalRoles = []string{role("*idp-admins*")}

// newAuth signs in dev as the role named for the mappings it should match, joined by "+"
// ("idp-team-a+idp-acct-b"), or as the role itself when it starts with "bedrock-user-".
func newAuth(t *testing.T, dev []string) *auth.Auth {
	t.Helper()
	devRole := ""
	if len(dev) > 0 {
		devRole = role(strings.Join(dev, "+"))
	}
	au, err := auth.New(auth.Config{BaseURL: "http://127.0.0.1", SessionSecret: secret, Log: quiet, DevRole: devRole,
		STS: &auth.Verifier{}, Tickets: &tickets{},
		Authorize: func(c fleet.Caller, view weblogin.View) (string, string) {
			snap := snapshot()
			a := data.Resolve(c, globalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles)
			if !a.Any() {
				return "", ""
			}
			a, deny := data.Narrow(a, c, snap.Groups, view)
			if !a.Any() {
				return "", deny
			}
			return a.Roles(), ""
		}})
	if err != nil {
		t.Fatal(err)
	}
	return au
}

// tickets is an in-memory auth.Tickets.
type tickets struct {
	mu    sync.Mutex
	codes map[string]string
	used  map[string]bool
}

func (k *tickets) UseNonce(_ context.Context, n string, _ time.Time) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.used == nil {
		k.used = map[string]bool{}
	}
	if k.used[n] {
		return false, nil
	}
	k.used[n] = true
	return true, nil
}

func (k *tickets) PutLoginCode(_ context.Context, id, v string, _ time.Time) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.codes == nil {
		k.codes = map[string]string{}
	}
	k.codes[id] = v
	return nil
}

func (k *tickets) TakeLoginCode(_ context.Context, id string, _ time.Time) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v := k.codes[id]
	delete(k.codes, id)
	return v, nil
}

func (k *tickets) DeleteExpiredLogins(context.Context, time.Time) (int64, error) { return 0, nil }

// signIn returns a session cookie for a developer matching the named mappings, sealed with the
// same secret.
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

func TestUnknownPathAndBadMonth(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	if code, body, _ := a.get(t, "/nope", c); code != 404 || !strings.Contains(body, "<h1>Not Found</h1>") || !strings.Contains(body, `href="/"`) {
		t.Errorf("page: %d %s", code, body)
	}
	if code, body, h := a.get(t, "/api/nope", c); code != 404 || h.Get("Content-Type") != "application/json" || !strings.Contains(body, `"error"`) {
		t.Errorf("api: %d %s", code, body)
	}
	// Setups has no Month: a month it can't show is dropped silently, not refused.
	if code, body, _ := a.get(t, "/setups?month=1999-01", c); code != 200 || !strings.Contains(body, "<h1>Setups</h1>") || strings.Contains(body, "month=1999-01") {
		t.Errorf("bad month: %d %s", code, body)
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
	if code, body, _ := a.get(t, "/audit", c); code != 200 || !strings.Contains(body, "achen@example.com") || !strings.Contains(body, ">AWS identity</th>") || strings.Contains(body, ">Subject</th>") {
		t.Errorf("audit: %d %s", code, body)
	}
}

func TestGroupAdminSeesOnlyTheirGroup(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-team-a", "idp-other")
	mainOf := func(body string) string {
		if _, rest, ok := strings.Cut(body, `<main id="main">`); ok {
			return rest
		}
		return body
	}
	for _, path := range []string{"/", "/api/dashboard", "/?compare=2026-04", "/setups", "/setups?format=csv", "/setups/111122223333/a1",
		"/api/setups/111122223333/a1", "/regions", "/models?format=csv", "/products", "/products?format=csv", "/spend", "/spend?by=month&format=csv", "/groups", "/groups?format=csv",
		"/users?account=111122223333"} {
		code, body, _ := a.get(t, path, c)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		for _, leak := range []string{"bsmith", "team-b", "999988887777", "20.00"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s shows %s:\n%s", path, leak, body)
			}
		}
		// 444455556666 is also testAccount (the caller's own account), so it appears in the
		// sidebar's "Copy ARN" button and as the caller's own in-scope reader on /groups; it must
		// never appear as team-b's account in <main> or non-/groups API/CSV responses.
		if path != "/groups" && path != "/groups?format=csv" && strings.Contains(mainOf(body), "444455556666") {
			t.Errorf("%s shows 444455556666 in main:\n%s", path, mainOf(body))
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
		if code, body, _ := a.get(t, path, c); code != 400 || strings.Contains(mainOf(body), "444455556666") {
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
	for _, want := range []string{`<span class="role">Account admin: 444455556666</span>`, `<span aria-hidden="true">Account: 444455556666</span>`} {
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
	for _, path := range []string{"/", "/api/dashboard", "/setups", "/setups?format=csv", "/setups/444455556666/b1", "/products", "/regions",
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
	if !strings.Contains(body, "Setup: 444455556666/b1") || strings.Contains(body, "Account admin: 444455556666/b1") || !strings.Contains(body, `href="/setups/444455556666/b1"`) {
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
	a.data.snap.Accounts = []fleet.AccountAdmin{{Account: "444455556666", Name: "eu-products", Roles: []string{role("*idp-acct-b*")},
		Setups: map[string]fleet.SetupAdmins{"b1": {Roles: []string{role("*idp-setup-b1*")}}}},
		{Account: "111122223333", Name: "ignored", Roles: []string{"arn:aws:iam::111122223333:role/x"}}}
	_, body, _ := a.get(t, "/setups", signIn(t, "idp-admins"))
	if !strings.Contains(body, "eu-products (444455556666)") || !strings.Contains(body, "platform (111122223333)") || strings.Contains(body, "ignored") {
		t.Errorf("names: the mapping's name, unless account_names has one")
	}
	_, body, _ = a.get(t, "/access", signIn(t, "idp-admins"))
	if !strings.Contains(body, `id="access-accounts"`) || !strings.Contains(body, `data-copy-text="arn:aws:iam::444455556666:role/*idp-acct-b*"`) ||
		!strings.Contains(body, `*idp-acct-b* · role · 444455556666`) ||
		!strings.Contains(body, `data-copy-text="arn:aws:iam::444455556666:role/*idp-setup-b1*"`) {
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
	_, body, _ := a.get(t, "/setups?account=12", c)
	if !strings.Contains(body, `<div class="notice error" role="alert">`) {
		t.Errorf("bad account: no error notice")
	}
	_, body, _ = a.get(t, "/products?month=1999-01", c)
	if !strings.Contains(body, `<div class="notice info" role="status">`) {
		t.Errorf("bad month: no info notice")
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
	snap.Groups[0].Readers = []string{role("someone-else")}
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
		strings.Contains(page, `<div class="notice info" role="status">`) || strings.Contains(page, `name="all"`) {
		t.Fatalf("hidden:\n%s", body)
	}
	if s, r := strings.Index(body, ">Status<"), strings.Index(body, ">Region<"); s < 0 || s > r {
		t.Errorf("Status is not the second column:\n%s", body)
	}
	if n := len(snap.Reports) - 2; !strings.Contains(page, fmt.Sprintf(`<span class="count">%d</span>`, n)) {
		t.Errorf("nav count is not %d", n)
	}
	if _, page, _ = a.get(t, "/setups?all=1", c); strings.Contains(mainTable(page), ">old<") {
		t.Fatalf("all=1 still shows removed setups")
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
	if code, body, _ := a.get(t, "/users", c); code != 200 || !strings.Contains(body, "bsmith@example.com") || !strings.Contains(body, "achen@example.com") || strings.Contains(body, "Pick an account") {
		t.Errorf("users without an account: %d %s", code, body)
	} else {
		if !strings.Contains(mainTable(body), `aria-sort="descending"`) {
			t.Errorf("users should default to Spend descending:\n%s", mainTable(body))
		}
		if !strings.Contains(body, `<span class="lbl">Users</span> <span class="count">2</span>`) {
			t.Errorf("global admin nav should show Users count 2:\n%s", body)
		}
	}
	if code, body, _ := a.get(t, "/users?account=111122223333&product=nonexistent", c); code != 200 || !strings.Contains(body, "No users match these filters.") {
		t.Errorf("users empty filter state: %d %s", code, body)
	}
	// Verify spend-descending order and role/view-as scoping when users have different spend.
	a.data.snap.Reports[0].People[0].SpendUSD = 5
	a.data.snap.Reports[1].People[0].SpendUSD = 25
	if _, body, _ := a.get(t, "/users", c); strings.Index(mainTable(body), "bsmith@example.com") > strings.Index(mainTable(body), "achen@example.com") {
		t.Errorf("users should sort by spend descending (bsmith $25 before achen $5):\n%s", mainTable(body))
	}
	if _, body, _ := a.get(t, "/users", signIn(t, "idp-team-a")); !strings.Contains(body, "achen@example.com") || strings.Contains(body, "bsmith@example.com") {
		t.Errorf("group admin /users leaked out-of-scope user")
	} else if !strings.Contains(body, `<span class="lbl">Users</span> <span class="count">1</span>`) {
		t.Errorf("group admin nav should show scoped Users count 1:\n%s", body)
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

func TestNavCountsFollowFilters(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	// Unfiltered /setups: 2 setups, 2 groups, 2 users, no "of ... in your scope" tooltip, plural summary.
	_, body, _ := a.get(t, "/setups", c)
	for _, want := range []string{
		`<span class="lbl">Setups</span> <span class="count">2</span>`,
		`<span class="lbl">Groups</span> <span class="count">2</span>`,
		`<span class="lbl">Users</span> <span class="count">2</span>`,
		`2 installed setups:`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("unfiltered /setups missing %q", want)
		}
	}
	if strings.Contains(body, `class="count" title="`) {
		t.Errorf("unfiltered /setups should not show filtered scope tooltip")
	}

	// Account filter on /setups and /: 1 of 2 for Setups, Groups, and Users; singular summary.
	for _, path := range []string{"/setups?account=111122223333", "/?account=111122223333"} {
		_, body, _ = a.get(t, path, c)
		for _, want := range []string{
			`<span class="lbl">Setups</span> <span class="count" title="1 of 2 in your scope">1</span>`,
			`<span class="lbl">Groups</span> <span class="count" title="1 of 2 in your scope">1</span>`,
			`<span class="lbl">Users</span> <span class="count" title="1 of 2 in your scope">1</span>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s missing %q", path, want)
			}
		}
		if path == "/setups?account=111122223333" && !strings.Contains(body, "1 installed setup:") {
			t.Errorf("%s should singularize summary: %s", path, body)
		}
	}

	// Status filter on /users: narrows Users badge only, keeps Setups/Groups unfiltered, singularizes "1 user.".
	a.data.snap.Reports[0].People[0].Paused = true
	_, body, _ = a.get(t, "/users?status=paused", c)
	for _, want := range []string{
		`<span class="lbl">Setups</span> <span class="count">2</span>`,
		`<span class="lbl">Users</span> <span class="count" title="1 of 2 in your scope">1</span>`,
		`<div class="hint">1 user.</div>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/users?status=paused missing %q", want)
		}
	}
}

func TestSetupPageShowsExportReaders(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	// Owner has ExportReaders from apply, plus another active setup in the same account with SharedWith.
	a.data.snap.Reports[0].ExportReaders = []string{"team6"}
	a.data.snap.Reports[0].DataRetention = "none in us-east-1"
	a.data.snap.Reports = append(a.data.snap.Reports, fleet.Report{
		Account: "111122223333", ID: "team7", DisplayID: "team-7", Status: fleet.StatusActive,
		SharedWith: "a1", ReportedAt: a.data.snap.Reports[0].ReportedAt,
	})
	code, body, _ := a.get(t, "/setups/111122223333/a1", c)
	if code != 200 || !strings.Contains(body, "<dt>Cost export</dt><dd>read by team-7, team6</dd>") {
		t.Fatalf("owner setup page missing export readers: %d\n%s", code, body)
	}
	if !strings.Contains(body, "<dt>Data retention</dt><dd>none in us-east-1</dd>") {
		t.Fatalf("owner setup page missing data retention:\n%s", body)
	}
	code, body, _ = a.get(t, "/setups/111122223333/team7", c)
	if code != 200 || !strings.Contains(body, "<dt>Cost export</dt><dd>shared with a1</dd>") {
		t.Fatalf("reader setup page missing shared_with: %d\n%s", code, body)
	}
	// Older report without ExportReaders or SharedWith still renders without a Cost export row.
	code, body, _ = a.get(t, "/setups/444455556666/b1", c)
	if code != 200 || strings.Contains(body, "<dt>Cost export</dt>") {
		t.Fatalf("unshared setup page should omit Cost export row: %d", code)
	}
	if !strings.Contains(body, "<dt>Data retention</dt><dd>unknown (bedrock-admin before data_retention)</dd>") {
		t.Fatalf("older report should show data retention unknown:\n%s", body)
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
	for _, path := range []string{"/spend?by=month&months=99", "/spend?by=week", "/products?product=nope",
		"/setups?account=12", "/api/dashboard?month=2026-13", "/api/dashboard?compare=2026-05", "/api/setups/111122223333/a1?compare=2026-05"} {
		if code, _, _ := a.get(t, path, c); code != 400 {
			t.Errorf("%s: %d", path, code)
		}
	}
}

// A dashboard filter it can't use is dropped with a note, and the page still shows the data: a
// month switched to the compare month must not blank it.
func TestDashboardDropsBadFilters(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	for _, tc := range []struct{ path, note, compare string }{
		{"/?month=2026-05&compare=2026-05", "May 2026 can&#39;t be compared with itself. Compared with April 2026 instead.", "2026-04"},
		{"/?month=2026-04&compare=2026-04", "April 2026 can&#39;t be compared with itself.", ""},
		{"/?month=2026-04&compare=none", "", ""},
		{"/?month=2026-05&compare=2026-04", "", "2026-04"},
		{"/?month=2026-04&compare=2026-03", "Not compared with March 2026: no setup here sent usage for it", ""},
		{"/?month=2026-04", "", ""},
		{"/?month=2026-04&compare=2025-01", "Not compared with January 2025", ""},
		{"/?month=2026-04&compare=2026-04&compare=2026-02", "April 2026 can&#39;t be compared with itself.", ""},
		{"/?account=444455556666", "", ""},
		{"/?compare=2027-01", "Not compared with &#34;2027-01&#34;: not in the future. Compared with April 2026 instead.", "2026-04"},
		{"/?month=2026-13", "Can&#39;t show month &#34;2026-13&#34; (use YYYY-MM), so this is May 2026.", "2026-04"},
		{"/?call_region=nowhere", "No usage called from nowhere in these months, so every region is shown.", "2026-04"},
		{"/?product=nope", "No usage of product nope in these months, so every product is shown.", "2026-04"},
	} {
		code, body, _ := a.get(t, tc.path, c)
		if code != 200 || !strings.Contains(body, `class="card kpi"`) || strings.Contains(body, `class="notice error"`) {
			t.Errorf("%s: %d, no data or an error", tc.path, code)
		}
		if tc.note != "" && !strings.Contains(body, tc.note) {
			t.Errorf("%s: no note %q", tc.path, tc.note)
		}
		if tc.compare == "" && strings.Contains(body, " instead.") {
			t.Errorf("%s: says it compared with another month, but compares with nothing", tc.path)
		}
		sel := `<option value="none" selected>Nothing</option>`
		if tc.compare != "" {
			sel = `<option value="` + tc.compare + `" selected>`
		}
		if !strings.Contains(body, sel) {
			t.Errorf("%s: compare %q not selected", tc.path, tc.compare)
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
	code, body, hd := a.get(t, "/setups", signIn(t, "idp-admins"))
	if code != 503 || hd.Get("Retry-After") == "" || !strings.Contains(body, "<h1>Still loading</h1>") {
		t.Errorf("loading page: %d %q\n%s", code, hd.Get("Retry-After"), body)
	}
}

func TestLogoutNeedsCSRF(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	_, body, _ := a.get(t, "/", c)
	i := strings.Index(body, `name="csrf" value="`)
	tok := body[i+len(`name="csrf" value="`):]
	tok = tok[:strings.IndexByte(tok, '"')]
	post := func(form url.Values) string {
		req, _ := http.NewRequest("POST", a.srv.URL+"/logout", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(c)
		res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusSeeOther {
			t.Errorf("logout: %d", res.StatusCode)
		}
		return res.Header.Get("Location")
	}
	// A bad token (a page of an older session) asks again; only the session's token signs out.
	if to := post(url.Values{"csrf": {"wrong"}}); to != "/logout" {
		t.Errorf("bad token: to %q", to)
	}
	if to := post(url.Values{"csrf": {tok}}); to != "/signed-out" {
		t.Errorf("good token: to %q", to)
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
	if strings.Contains(body, `class="tabs"`) || !strings.Contains(body, `id="overview"`) || !strings.Contains(body, `id="config"`) || !strings.Contains(body, `id="users"`) {
		t.Errorf("setup page should render one page with sections and no tabs")
	}
	for from, want := range map[string]string{
		"/setups/111122223333/a1?tab=users":                 "/setups/111122223333/a1#users",
		"/setups/111122223333/a1?tab=config&month=2026-04":  "/setups/111122223333/a1?month=2026-04#config",
		"/setups/111122223333/a1?tab=configuration":         "/setups/111122223333/a1#config",
		"/setups/111122223333/a1?tab=overview&compare=none": "/setups/111122223333/a1?compare=none#overview",
		"/setups/111122223333/a1?tab=unknown&month=2026-04": "/setups/111122223333/a1?month=2026-04",
	} {
		if code, _, h := a.get(t, from, c); code != http.StatusMovedPermanently || h.Get("Location") != want {
			t.Errorf("%s: %d -> %q, want 301 -> %q", from, code, h.Get("Location"), want)
		}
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
	srv := &Server{Auth: newAuth(t, nil)}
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

func TestSignInPages(t *testing.T) {
	newUnauth := func(ver string) *app {
		return newApp(t, func(s *Server) {
			au, err := auth.New(auth.Config{BaseURL: "https://fleet.example.com", SessionSecret: secret, Log: quiet,
				STS: &auth.Verifier{}, Tickets: &tickets{}, Authorize: func(fleet.Caller, weblogin.View) (string, string) { return "", "" }})
			if err != nil {
				t.Fatal(err)
			}
			s.Auth = au
			s.Version = ver
		})
	}
	a := newUnauth("")
	for path, wants := range map[string][]string{
		"/login": {
			"bedrock-fleet web login https://fleet.example.com",
			"bedrock-admin web login https://fleet.example.com",
			"Development build",
		},
		"/signed-out": {
			"bedrock web login https://fleet.example.com",
			"bedrock-admin web login https://fleet.example.com",
			"Development build",
		},
	} {
		code, body, h := a.get(t, path, nil)
		if code != 200 || !strings.Contains(h.Get("Content-Security-Policy"), "form-action 'self';") {
			t.Errorf("%s: %d, bad CSP\n%s", path, code, body)
		}
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %q\n%s", path, want, body)
			}
		}
	}
	// When Version is set, /login and /signed-out render "Version <ver>" instead of "Development build".
	b := newUnauth("v1.2.3")
	for _, path := range []string{"/login", "/signed-out"} {
		code, body, _ := b.get(t, path, nil)
		if code != 200 || !strings.Contains(body, "Version v1.2.3") || strings.Contains(body, "Development build") {
			t.Errorf("%s with version: code=%d\n%s", path, code, body)
		}
	}
}

func TestMyUsage(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	snap.Reports[1].People[0].Role = "bedrock-user-b1-bsmith"
	snap.Reports[1].People[0].LimitUSD = 50
	snap.Usage["2026-05"][fleet.Key(testAccount, "b1")].People = []usage.FleetPerson{{Role: "bedrock-user-b1-bsmith", TrackedUSD: 12.5,
		Models: []usage.Amount{{Key: "claude-sonnet-4", USD: 12.5}}}}
	a.data.snap = snap
	c := signIn(t, "bedrock-user-b1-bsmith")
	code, body, _ := a.get(t, "/me", c)
	if code != 200 {
		t.Fatalf("/me: %d\n%s", code, body)
	}
	for _, want := range []string{"<h1>My usage</h1>", `<span class="n">$12.50</span>`, "claude-sonnet-4", `href="/me"`, ">Bedrock user<", " UTC (billing lags"} {
		if !strings.Contains(body, want) {
			t.Errorf("/me: no %q", want)
		}
	}
	// Nothing of the fleet: no other person, setup or admin page.
	for _, leak := range []string{"achen@example.com", "bsmith@example.com", ">a1<", "/a1", `href="/setups"`, `href="/users"`, `id="find-open"`, "$20"} {
		if strings.Contains(body, leak) {
			t.Errorf("/me shows %q", leak)
		}
	}
	for _, path := range []string{"/", "/setups", "/users?account=444455556666", "/setups/444455556666/b1", "/access", "/spend"} {
		if code, _, h := a.get(t, path, c); code != http.StatusFound || h.Get("Location") != "/me" {
			t.Errorf("%s: %d to %q, want a redirect to /me", path, code, h.Get("Location"))
		}
	}
	for _, path := range []string{"/api/dashboard", "/api/search", "/users?format=csv", "/setups?format=json", "/api/setups/444455556666/b1"} {
		if code, body, _ := a.get(t, path, c); code != http.StatusForbidden || strings.Contains(body, "bsmith") {
			t.Errorf("%s: %d %s, want 403", path, code, body)
		}
	}
	// An admin without a personal role has no My usage.
	if code, _, h := a.get(t, "/me", signIn(t, "idp-admins")); code != http.StatusFound || h.Get("Location") != "/" {
		t.Errorf("admin /me: %d %q", code, h.Get("Location"))
	}
}

func TestNoAccess(t *testing.T) {
	a := newApp(t)
	// A role nobody mapped: dev sign-in lets it in, every page says who it is and how to get access.
	c := signIn(t, "idp-team-a")
	a.data.snap.Groups = nil
	for _, path := range []string{"/", "/me", "/setups"} {
		code, body, _ := a.get(t, path, c)
		if code != http.StatusForbidden || !strings.Contains(body, role("idp-team-a")) || !strings.Contains(body, "bedrock-fleet account set 444455556666") ||
			!strings.Contains(body, `<span class="nowrap">--role</span>`) {
			t.Errorf("%s: %d\n%s", path, code, body)
		}
	}
	if code, _, _ := a.get(t, "/api/dashboard", c); code != http.StatusForbidden {
		t.Errorf("api: %d", code)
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
		for _, want := range []string{chart, `id="spend-data"`, `href="/spend" title="Spend" aria-current="page"`, "<title>Spend · Bedrock fleet</title>", "<h1>Spend</h1>",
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
	if strings.Contains(page, `name="month"`) {
		t.Error("/groups should not have a Month picker")
	}
	if !strings.Contains(page, `<td class="num">$20.00</td>`) ||
		!strings.Contains(page, `<td class="key" title="team-b"><a href="/?group=team-b">team-b</a></td>`) ||
		!strings.Contains(page, `<a href="/setups?account=444455556666"`) ||
		!strings.Contains(page, `444455556666 (all setups)`) ||
		!strings.Contains(page, `role/*idp-team-b*`) ||
		!strings.Contains(page, `<th class="num"><a class="sorter" href="/groups?sort=spend"`) {
		t.Errorf("/groups spend, members, admins, group link, or numeric header class missing:\n%s", page)
	}
	// A ?month= query on /groups still renders 200 without errors and ignores the month filter.
	code, page, _ := a.get(t, "/groups?month=2026-04", signIn(t, "idp-admins"))
	if code != http.StatusOK || !strings.Contains(page, `href="/?group=team-b"`) || strings.Contains(page, `month=2026-04`) {
		t.Errorf("/groups?month=2026-04: code=%d, unexpected month carry:\n%s", code, page)
	}
	// Selecting a group on / shows the Group dropdown selected, group details bar, and carries group to other pages.
	_, page, _ = a.get(t, "/?group=team-a", signIn(t, "idp-admins"))
	for _, want := range []string{
		`<option selected>team-a</option>`,
		`class="groupbar"`,
		`111122223333 (all setups)`,
		`role/*idp-team-a*`,
		`class="filterbar"`,
		`href="/setups?group=team-a"`,
		`href="/products?group=team-a"`,
		`data-filters="reset" href="/"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("/?group=team-a missing %q", want)
		}
	}
	_, page, _ = a.get(t, "/setups", signIn(t, "idp-admins"))
	if !strings.Contains(page, `<td class="key" title="a1 · `) {
		t.Error("/setups: setup ID not a key cell")
	}
}

func TestSharedFiltersCarryAndReset(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	// On /products with group, product, call_region and a past month:
	// - /spend gets all of them
	// - /setups gets month + group (drops product and call_region)
	// - /users gets month + group + product (drops call_region)
	// - /groups gets none of them
	// - Clear filters resets all shared filters
	code, page, _ := a.get(t, "/products?group=team-a&product=rancher&call_region=us-east-1&month=2026-04", c)
	if code != http.StatusOK {
		t.Fatalf("/products: %d", code)
	}
	for _, want := range []string{
		`<option selected>team-a</option>`,
		`href="/spend?month=2026-04&amp;group=team-a&amp;product=rancher&amp;call_region=us-east-1"`,
		`href="/setups?month=2026-04&amp;group=team-a"`,
		`href="/users?month=2026-04&amp;group=team-a&amp;product=rancher"`,
		`href="/groups"`,
		`class="filterbar"`,
		`data-filters="reset" href="/products"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("/products missing %q", want)
		}
	}
	// Incompatible dependent filter (b1 is in viewer's scope, not in team-a) is dropped gracefully with a notice.
	code, page, _ = a.get(t, "/setups?group=team-a&id=b1", c)
	if code != http.StatusOK || !strings.Contains(page, "b1 is not in group team-a") || !strings.Contains(page, `>a1<`) {
		t.Errorf("/setups?group=team-a&id=b1: code=%d, expected graceful fallback to team-a setups", code)
	}
}

func TestViewAsGroupAdmin(t *testing.T) {
	a := newApp(t)
	post := func(path string, c *http.Cookie, form url.Values) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, a.srv.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(c)
		res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	csrfOf := func(body string) string {
		i := strings.Index(body, `name="csrf" value="`)
		if i < 0 {
			t.Fatalf("no csrf token in page")
		}
		tok := body[i+len(`name="csrf" value="`):]
		return tok[:strings.IndexByte(tok, '"')]
	}

	// Global admin sees the entry points in /groups and the account menu.
	globalCookie := signIn(t, "idp-admins")
	_, body, _ := a.get(t, "/groups", globalCookie)
	tok := csrfOf(body)
	for _, want := range []string{`class="menu-viewas"`, `View as admin`, `action="/view-as"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("global admin /groups missing %q", want)
		}
	}

	// Non-global admins (group admin and account admin) cannot see or invoke /view-as.
	for _, role := range []string{"idp-team-a", "acct-b-admin"} {
		nc := signIn(t, role)
		_, nb, _ := a.get(t, "/", nc)
		if strings.Contains(nb, `menu-viewas`) || strings.Contains(nb, `viewas-bar`) {
			t.Errorf("%s should not see view-as controls", role)
		}
		ntok := csrfOf(nb)
		res := post("/view-as", nc, url.Values{"csrf": {ntok}, "group": {"team-a"}})
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s POST /view-as: got %d, want 403", role, res.StatusCode)
		}
	}

	// Invalid CSRF and unknown group are rejected.
	if res := post("/view-as", globalCookie, url.Values{"csrf": {"wrong"}, "group": {"team-a"}}); res.StatusCode != http.StatusForbidden {
		t.Errorf("bad csrf: got %d, want 403", res.StatusCode)
	}
	if res := post("/view-as", globalCookie, url.Values{"csrf": {tok}, "group": {"no-such-group"}}); res.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown group: got %d, want 400", res.StatusCode)
	}

	// Global admin enters preview mode for team-a.
	res := post("/view-as", globalCookie, url.Values{"csrf": {tok}, "group": {"team-a"}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("enter view-as: %d -> %q", res.StatusCode, res.Header.Get("Location"))
	}
	var previewCookie *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == globalCookie.Name {
			previewCookie = c
		}
	}
	if previewCookie == nil {
		t.Fatal("enter view-as did not set updated session cookie")
	}

	// While previewing team-a: banner is visible, scope matches a real team-a group admin.
	code, body, _ := a.get(t, "/", previewCookie)
	if code != http.StatusOK {
		t.Fatalf("preview /: %d", code)
	}
	for _, want := range []string{`class="viewas-bar"`, `Viewing as group admin of <strong>team-a</strong>`, `Exit preview`, `a1`, `Group: team-a`} {
		if !strings.Contains(body, want) {
			t.Errorf("preview / missing %q", want)
		}
	}
	for _, leak := range []string{`>b1<`, `/b1`, `href="/access"`, `href="/audit"`} {
		if strings.Contains(body, leak) {
			t.Errorf("preview / leaked %q", leak)
		}
	}
	if _, mainBody, ok := strings.Cut(body, `<main id="main">`); !ok || strings.Contains(mainBody, `444455556666`) {
		t.Errorf("preview / leaked 444455556666 in main")
	}
	for _, forbidden := range []string{"/access", "/audit"} {
		if c, _, _ := a.get(t, forbidden, previewCookie); c != http.StatusForbidden {
			t.Errorf("preview %s: got %d, want 403", forbidden, c)
		}
	}
	if c, _, _ := a.get(t, "/setups/444455556666/b1", previewCookie); c != http.StatusNotFound {
		t.Errorf("preview out-of-group setup: got %d, want 404", c)
	}
	// /groups while previewing hides other groups from the table, hides full reader ARNs, and omits the preview button.
	_, gbody, _ := a.get(t, "/groups", previewCookie)
	_, tbody, _ := strings.Cut(gbody, "<tbody>")
	if !strings.Contains(tbody, "team-a") || strings.Contains(tbody, "team-b") || strings.Contains(tbody, "999988887777") || strings.Contains(tbody, "View as admin") {
		t.Errorf("preview /groups table leaked global info:\n%s", tbody)
	}

	// Exit preview mode restores global admin view.
	res = post("/view-as", previewCookie, url.Values{"csrf": {tok}, "group": {""}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("exit view-as: %d -> %q", res.StatusCode, res.Header.Get("Location"))
	}
	var exitedCookie *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == globalCookie.Name {
			exitedCookie = c
		}
	}
	if exitedCookie == nil {
		t.Fatal("exit view-as did not set updated session cookie")
	}
	code, body, _ = a.get(t, "/access", exitedCookie)
	if code != http.StatusOK || strings.Contains(body, `class="viewas-bar"`) {
		t.Errorf("after exit /access: code=%d, banner still present=%v", code, strings.Contains(body, `class="viewas-bar"`))
	}

	// If the previewed group is deleted from the snapshot, the request falls back cleanly.
	origGroups := a.data.snap.Groups
	a.data.snap.Groups = nil
	code, body, _ = a.get(t, "/", previewCookie)
	a.data.snap.Groups = origGroups
	if code != http.StatusOK || strings.Contains(body, `class="viewas-bar"`) {
		t.Errorf("deleted group preview: code=%d, banner still present=%v", code, strings.Contains(body, `class="viewas-bar"`))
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

func TestMonthBoundaryShowsTheMonthBefore(t *testing.T) {
	first := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	a := newApp(t, func(s *Server) { s.Now = func() time.Time { return first } })
	// The new month's first file: one day, nothing billed yet, as setups send on the 1st.
	a.data.snap.Usage["2026-06"] = map[string]*usage.FleetUsage{fleet.Key("111122223333", "a1"): {Schema: 1, Account: "111122223333", ID: "a1", Month: "2026-06",
		Days: []usage.FleetDay{{Date: "2026-06-01"}}}}
	c := signIn(t, "idp-admins")
	for _, path := range []string{"/", "/products", "/regions", "/models", "/spend", "/spend?by=month"} {
		code, body, _ := a.get(t, path, c)
		if code != 200 || !strings.Contains(body, `<p class="monthhint" role="status">`) ||
			!strings.Contains(body, "Showing May 2026 · June 2026&#39;s first numbers arrive on the 2nd") || strings.Contains(body, `class="notice info"`) ||
			!strings.Contains(body, `<option value="2026-05" selected>`) || !strings.Contains(body, ">Show June 2026</a>") {
			t.Errorf("%s: %d, doesn't fall back to May:\n%s", path, code, body)
		}
		if !strings.Contains(body, "May 2026") || (path == "/" && !strings.Contains(body, `<div class="sub">May 2026`)) {
			t.Errorf("%s: not May's usage", path)
		}
	}
	// /groups has no Month picker, and still settles to May 2026 until June is billed.
	if code, body, _ := a.get(t, "/groups", c); code != 200 || strings.Contains(body, `name="month"`) ||
		!strings.Contains(body, "May 2026 (June 2026 not billed yet)") {
		t.Errorf("/groups on the 1st: %d, doesn't settle to May:\n%s", code, body)
	}
	// A chosen month is kept, and its empty state says why.
	_, body, _ := a.get(t, "/products?month=2026-06", c)
	if strings.Contains(body, "Showing May") || !strings.Contains(body, "No usage in June 2026 yet: AWS bills each day about a day later") {
		t.Errorf("chosen June: %s", body)
	}
	if _, body, _ := a.get(t, "/?month=2026-06", c); !strings.Contains(body, `<p class="monthhint" role="status">`) ||
		!strings.Contains(body, "<span>No billed usage for June 2026 yet · ") {
		t.Errorf("dashboard, chosen June: no hint that it isn't billed yet")
	}
	// Once June is billed, it's shown.
	a.data.snap.Usage["2026-06"][fleet.Key("111122223333", "a1")].AsOf = first.Format(time.RFC3339)
	if _, body, _ := a.get(t, "/products", c); strings.Contains(body, "Showing May") || !strings.Contains(body, `<option value="2026-06" selected>`) {
		t.Errorf("billed June still falls back")
	}
}

func TestUsageNotices(t *testing.T) {
	snap := snapshot()
	old := snap.Reports[0]
	old.ID, old.Version = "c1", "1.1.0"
	snap.Reports = append(snap.Reports, old)
	// b1's daily run stopped three days ago; a manual apply since refreshed its report, not its usage.
	b1 := snap.Usage["2026-05"][fleet.Key("444455556666", "b1")]
	b1.AsOf = now.Add(-74 * time.Hour).Format(time.RFC3339)
	b1.UpdatedAt = b1.AsOf
	for i := range snap.Reports {
		if snap.Reports[i].ID == "b1" {
			snap.Reports[i].Source, snap.Reports[i].Version = fleet.SourceApply, "1.2.0"
		}
	}
	// a1 doesn't split by model.
	snap.Usage["2026-05"][fleet.Key("111122223333", "a1")].Products[0].Models = nil
	a := newApp(t)
	a.data.snap = snap
	c := signIn(t, "idp-admins")
	_, body, _ := a.get(t, "/models", c)
	for _, want := range []string{
		"Spend for May 2026 is incomplete for 2 setups: their daily usage is missing or stopped.",
		`<a href="/setups?reporting=stopped">Stopped setups</a>`,
		"111122223333/c1: bedrock-admin 1.1.0 doesn&#39;t send daily usage; upgrade to 1.2.0 or later and apply",
		"444455556666/b1: the daily run hasn&#39;t reported since May 17",
		"check the errors of its daily-run Lambda in that account (CloudWatch log group /aws/lambda/bedrock-monthly-unpause-b1)",
		"1 setup doesn&#39;t split its usage by model, so its spend is under (unknown).",
		"2 setups sent usage; AWS billing data up to May 20 10:00 UTC.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q", want)
		}
	}
	// One notice, collapsed, listing each setup once: the stopped one first.
	if strings.Count(body, `<div class="notice warn"`) != 2 || strings.Count(body, "<summary>Which") != 1 || strings.Count(body, "444455556666/b1:") != 1 ||
		strings.Index(body, "444455556666/b1:") > strings.Index(body, "111122223333/c1:") {
		t.Errorf("want one usage notice (and the unsplit one), b1 listed once before c1")
	}
	// Alone in view, b1 is checked against its own report.
	_, body, _ = a.get(t, "/models?account=444455556666", c)
	if !strings.Contains(body, "444455556666/b1: the daily run hasn&#39;t reported since May 17") {
		t.Errorf("a stopped export alone in view isn't flagged")
	}
	_, body, _ = a.get(t, "/setups/444455556666/b1", c)
	if !strings.Contains(body, "Its daily usage stopped, so its spend after that is missing here: the daily run hasn&#39;t reported since May 17 (its last report, on ") ||
		!strings.Contains(body, "came from bedrock-admin apply 1.2.0)") {
		t.Errorf("the setup's page doesn't say its export stopped")
	}
	var sp setupPage
	_, js, _ := a.get(t, "/api/setups/444455556666/b1", c)
	if err := json.Unmarshal([]byte(js), &sp); err != nil || len(sp.Charts.Series) == 0 {
		t.Fatalf("setup API: %v", err)
	}
	if d := sp.Charts.Series[0].Daily; len(d) < 18 || d[16] == nil || d[17] != nil {
		t.Errorf("days after b1's export stopped should be unknown, not $0: %v", d)
	}
	if sp.Detail.Stats.ForecastUSD != nil || !strings.Contains(body, "Not forecast: its daily usage stopped") {
		t.Errorf("b1 is forecast from a stopped export")
	}
	_, body, _ = a.get(t, "/setups/111122223333/a1", c)
	if strings.Contains(body, "daily usage stopped") || !strings.Contains(body, "Not split by model: released bedrock-admin versions") {
		t.Errorf("a1's page: usage flagged as stopped, or no word that it isn't split by model")
	}
	if _, body, _ = a.get(t, "/setups", c); strings.Count(body, ">daily run stopped<") != 1 {
		t.Errorf("the setups table doesn't mark b1's daily run as stopped")
	}
	// A setup with little use: its last charge is old, but its daily run refreshed the file today.
	b1.UpdatedAt = now.Add(-2 * time.Hour).Format(time.RFC3339)
	_, body, _ = a.get(t, "/models", c)
	if _, sb, _ := a.get(t, "/setups", c); strings.Contains(sb, "daily run stopped") {
		t.Errorf("a quiet setup is marked as stopped")
	}
	if strings.Contains(body, "the daily run hasn&#39;t reported") || strings.Contains(body, "reporting=stopped") || !strings.Contains(body, "AWS billing data up to May 20 10:00 UTC") {
		t.Errorf("a fresh file with an old last charge is flagged, or holds back the as-of time")
	}
	// The run is fine but the cost export it reads stopped.
	b1.ExportAt = now.Add(-80 * time.Hour).Format(time.RFC3339)
	_, body, _ = a.get(t, "/models", c)
	if !strings.Contains(body, "444455556666/b1: AWS hasn&#39;t written its cost export since May 17; check the export in that account") {
		t.Errorf("a stale export isn't flagged")
	}
}

func TestMyUsageOnTheFirst(t *testing.T) {
	first := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	a := newApp(t, func(s *Server) { s.Now = func() time.Time { return first } })
	snap := snapshot()
	snap.Reports[1].People[0].Role = "bedrock-user-b1-bsmith"
	snap.Reports[1].Month = "2026-06"
	snap.Usage["2026-05"][fleet.Key(testAccount, "b1")].People = []usage.FleetPerson{{Role: "bedrock-user-b1-bsmith", TrackedUSD: 12.5}}
	a.data.snap = snap
	// Not picked: May, with the admin pages' hint and a link to June.
	_, body, _ := a.get(t, "/me", signIn(t, "bedrock-user-b1-bsmith"))
	for _, want := range []string{`class="monthhint"`, "Showing May 2026 · June 2026&#39;s first numbers arrive on the 2nd", `href="/me?month=2026-06">Show June 2026</a>`,
		`<option value="2026-05" selected>`, "$12.50"} {
		if !strings.Contains(body, want) {
			t.Errorf("/me on the 1st: no %q", want)
		}
	}
	// Picked: June, not billed yet.
	_, body, _ = a.get(t, "/me?month=2026-06", signIn(t, "bedrock-user-b1-bsmith"))
	if !strings.Contains(body, "Your usage for June 2026 isn&#39;t billed yet") || strings.Contains(body, "include_emails is off") || strings.Contains(body, "monthhint") {
		t.Errorf("/me?month=2026-06 on the 1st:\n%s", body)
	}
}

func TestDashboardPastMonth(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	gone := snap.Reports[0]
	gone.ID, gone.Status, gone.Month = "old", fleet.StatusUninstalled, "2026-04"
	snap.Reports = append(snap.Reports, gone)
	snap.Usage["2026-04"][fleet.Key("111122223333", "old")] = snap.Usage["2026-04"][fleet.Key("111122223333", "a1")]
	a.data.snap = snap
	_, body, _ := a.get(t, "/?month=2026-04", signIn(t, "idp-admins"))
	for _, want := range []string{"Setups reporting now", "April 2026 is over: its total is the spend.", `/setups/111122223333/old`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q", want)
		}
	}
	if strings.Contains(body, "Spend to date") {
		t.Errorf("a past month's spend isn't to date")
	}
	if strings.Contains(body, `<th class="num sortable">Forecast</th>`) {
		t.Errorf("a past month has no forecast column: it would repeat the spend")
	}
	_, body, _ = a.get(t, "/", signIn(t, "idp-admins"))
	if !strings.Contains(body, `<th class="num sortable">Forecast</th>`) {
		t.Errorf("the current month lost its forecast column")
	}
}

func TestFiltersMatchAcrossPages(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	var all, one struct {
		Summary fleet.Summary
		Setups  []json.RawMessage
	}
	_, body, _ := a.get(t, "/api/dashboard?compare=none", c)
	_ = json.Unmarshal([]byte(body), &all)
	code, body, _ := a.get(t, "/api/dashboard?compare=none&account=111122223333", c)
	if code != 200 || json.Unmarshal([]byte(body), &one) != nil || len(one.Setups) != 1 || one.Summary.SpendUSD >= all.Summary.SpendUSD {
		t.Fatalf("dashboard account: %d %s", code, body)
	}
	_, page, _ := a.get(t, "/?account=111122223333&id=a1", c)
	if !strings.Contains(page, `name="account">`) || !strings.Contains(page, `value="a1" data-accounts="111122223333" selected>`) ||
		!strings.Contains(page, `href="/spend?account=111122223333&amp;by=day&amp;id=a1`) {
		t.Errorf("dashboard pickers or links:\n%s", page)
	}
	if _, page, _ = a.get(t, "/?account=999988887777", c); !strings.Contains(page, "No setup matches 999988887777, so every setup is shown.") ||
		!strings.Contains(page, `class="card kpi"`) {
		t.Errorf("unknown account is not dropped with a note")
	}
	for path, want := range map[string]bool{"/products": true, "/spend": true, "/spend?by=month": true, "/regions": false, "/models": false} {
		if _, page, _ := a.get(t, path, c); strings.Contains(page, `name="call_region"`) != want {
			t.Errorf("%s: Called from shown %v, want %v", path, !want, want)
		}
	}
	if _, page, _ := a.get(t, "/spend?call_region=us-east-1", c); !strings.Contains(page, `<option value="us-east-1" selected>`) {
		t.Errorf("call_region not kept")
	}
	if code, _, _ := a.get(t, "/products?call_region=Not+A+Region", c); code != 400 {
		t.Errorf("bad call_region: %d", code)
	}
	// Versions that don't split by region leave only "unknown", which isn't something to filter by.
	snap := snapshot()
	for _, m := range snap.Usage {
		for _, u := range m {
			for i := range u.Products {
				u.Products[i].Regions = nil
			}
		}
	}
	a.data.snap = snap
	for _, path := range []string{"/", "/products", "/spend"} {
		if _, page, _ := a.get(t, path, c); strings.Contains(page, `name="call_region"`) {
			t.Errorf("%s: Called from offered with no known region", path)
		}
	}
}

func TestDashboardSaysWhenNothingIsSplit(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	_, page, _ := a.get(t, "/", c)
	if strings.Contains(page, "No setup splits its spend") {
		t.Fatalf("split usage is said to be unsplit")
	}
	snap := snapshot()
	for _, m := range snap.Usage {
		for _, u := range m {
			for i := range u.Products {
				u.Products[i].Regions, u.Products[i].Models = nil, nil
			}
		}
	}
	a.data.snap = snap
	_, page, _ = a.get(t, "/", c)
	why := template.HTMLEscapeString(unsplitWhy)
	for _, want := range []string{"No setup splits its spend by model. " + why, "No setup splits its spend by region called from. " + why,
		"Not split by model yet: see Models."} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q", want)
		}
	}
	if strings.Contains(page, `aria-label="Model rank per month"`) || strings.Contains(page, ">"+fleet.UnknownModel+"<") ||
		strings.Contains(page, `data-metric`) || strings.Contains(page, "so their spend is under "+fleet.UnknownModel) {
		t.Errorf("one (unknown) model is ranked as if it were real, with its toggles or a notice repeating the card")
	}
	for path, want := range map[string]string{"/models": "No setup splits its spend by model. " + why,
		"/regions":                        "No setup splits its spend by region called from. " + why,
		"/products?call_region=us-west-2": "No usage called from us-west-2: no setup splits its spend by region called from. " + why} {
		code, page, _ := a.get(t, path, c)
		if code != http.StatusOK || !strings.Contains(page, want) || strings.Contains(page, "<td>"+fleet.UnknownModel) ||
			strings.Contains(page, "<td>"+usage.UnknownRegion) || strings.Contains(page, "so their spend is under") {
			t.Errorf("%s: %d, want %q and no lone unknown row or notice repeating it", path, code, want)
		}
	}
}

func TestUsersSaysWhenEverySetupSendsCountsOnly(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	snap := snapshot()
	for i := range snap.Reports {
		snap.Reports[i].People = nil
	}
	a.data.snap = snap
	_, page, _ := a.get(t, "/users?status=paused", c)
	if !strings.Contains(page, "No users listed: the setups here send counts only (see above).") || strings.Contains(page, "No users with this status") {
		t.Errorf("an empty Users page blames the filter rather than the counts-only setups")
	}
}

func TestSetupPageWithoutUsageToCompare(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	// b1 sent no usage for April: no $0 line, and a note only when April was picked.
	_, page, _ := a.get(t, "/api/setups/444455556666/b1", c)
	if strings.Contains(page, `"2026-04"`) {
		t.Errorf("the default comparison draws a month b1 sent no usage for")
	}
	_, page, _ = a.get(t, "/setups/444455556666/b1?compare=2026-04", c)
	if !strings.Contains(page, "Not compared with April 2026: this setup sent no usage for it") {
		t.Errorf("a picked month without usage isn't explained")
	}
	_, page, _ = a.get(t, "/setups/111122223333/a1?compare=2026-04", c)
	if strings.Contains(page, "Not compared with") {
		t.Errorf("a1 has April usage, yet it isn't compared")
	}
	snap := snapshot()
	snap.Reports[0].People = nil
	a.data.snap = snap
	_, page, _ = a.get(t, "/setups/111122223333/a1", c)
	if !strings.Contains(page, "No users listed: it sends counts only (see above).") || strings.Contains(page, "Users (0)") {
		t.Errorf("a counts-only setup's page reads as if it had no users")
	}
}

func TestDashboardWithoutGroupsSaysHowToMakeOne(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	snap := snapshot()
	snap.Groups = nil
	a.data.snap = snap
	_, page, _ := a.get(t, "/", c)
	if strings.Contains(page, "(no group)") || !strings.Contains(page, "No groups yet: <code>bedrock-fleet group add</code> makes one.") {
		t.Errorf("a fleet without groups shows (no group) rather than how to make one")
	}
}

func TestWithMonth(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"/", "/?month=2026-03"},
		{"/products", "/products?month=2026-03"},
		{"/setups?sort=spend&amp;dir=asc", "/setups?sort=spend&amp;dir=asc&amp;month=2026-03"},
		{"?page=2", "?page=2&amp;month=2026-03"},
		{"/setups/111122223333/a1#users", "/setups/111122223333/a1?month=2026-03#users"},
		{"/products?month=2026-01", "/products?month=2026-01"},
		{"/static/app.css", "/static/app.css"},
		{"/api/search", "/api/search"},
		{"//example.com/x", "//example.com/x"},
		{"/logout", "/logout"},
	} {
		if got := withMonth(c.in, "2026-03"); got != c.want {
			t.Errorf("withMonth(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	page := []byte(`<a href="/users">u</a><a data-month="reset" href="/products">back</a><a href="https://aws.amazon.com/">aws</a>`)
	want := `<a href="/users?month=2026-03">u</a><a data-month="reset" href="/products">back</a><a href="https://aws.amazon.com/">aws</a>`
	if got := string(carryMonth(page, "2026-03")); got != want {
		t.Errorf("carryMonth = %s", got)
	}
	if got := string(carryMonth(page, "")); got != string(page) {
		t.Errorf("no month: %s", got)
	}
	now := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	for m, want := range map[string]string{"2026-03": "2026-03", "2026-05": "2026-05", "": "", "2026-13": "", "2027-01": "", "1999-01": ""} {
		if got := carriedMonth(&url.URL{RawQuery: "month=" + m}, now); got != want {
			t.Errorf("carriedMonth(%q) = %q", m, got)
		}
	}
	if got := backToCurrent(&url.URL{Path: "/", RawQuery: "month=2026-03&compare=none"}, "2026-03", now); got != "/?compare=none" {
		t.Errorf("backToCurrent = %q", got)
	}
	if got := backToCurrent(&url.URL{Path: "/"}, "2026-05", now); got != "" {
		t.Errorf("backToCurrent of the current month = %q", got)
	}
}

// A month picked on one page stays in every link, so the next page shows it; a page without a
// Month passes it on, and Back to current month drops it.
func TestMonthCarries(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	_, body, _ := a.get(t, "/?month=2026-04", c)
	for _, want := range []string{`href="/products?month=2026-04"`, `href="/setups?month=2026-04"`, `href="/users?month=2026-04"`,
		`href="/setups/111122223333/a1?month=2026-04"`, `<a class="btn ghost backcur" data-month="reset" href="/" aria-label="Back to current month" title="Back to current month">`, `<meta name="fleet-month" content="2026-04">`} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard: no %s", want)
		}
	}
	if strings.Contains(body, "app.css?month") || strings.Contains(body, `.css&amp;month`) {
		t.Errorf("dashboard: an asset carries the month")
	}
	_, body, _ = a.get(t, "/setups?month=2026-04", c)
	if !strings.Contains(body, `<input type="hidden" name="month" value="2026-04">`) || !strings.Contains(body, `href="/products?month=2026-04"`) || strings.Contains(body, "backcur") {
		t.Errorf("setups: the month isn't passed on")
	}
	_, body, _ = a.get(t, "/products?month=2026-04", c)
	if !strings.Contains(body, `<option value="2026-04" selected>`) || strings.Contains(body, `<input type="hidden" name="month"`) || !strings.Contains(body, `class="btn ghost backcur" data-month="reset" href="/products"`) {
		t.Errorf("products: not April")
	}
	_, body, _ = a.get(t, "/setups/111122223333/a1?month=2026-04", c)
	if !strings.Contains(body, `<option value="2026-04" selected>`) || !strings.Contains(body, "Back to current month") {
		t.Errorf("setup: not April")
	}
	// The current month, or none, has no Back link and carries nothing new.
	if _, body, _ = a.get(t, "/products", c); strings.Contains(body, "backcur") || strings.Contains(body, "fleet-month") {
		t.Errorf("products: carries a month it wasn't given")
	}
	// A month the app can't show is dropped, with a note, rather than refused.
	for _, path := range []string{"/products?month=2026-13", "/products?month=2027-01"} {
		code, body, _ := a.get(t, path, c)
		if code != 200 || !strings.Contains(body, "Can&#39;t show month") || strings.Contains(body, "month=2026-13") || strings.Contains(body, "month=2027-01") {
			t.Errorf("%s: %d, not dropped", path, code)
		}
	}
}

func TestProfile(t *testing.T) {
	a := newApp(t)
	for name, c := range map[string]struct {
		roles     []string
		want, not []string
	}{
		"global": {[]string{"idp-admins"}, []string{"<h1>Your profile</h1>", "Global admin", "The whole fleet", "*idp-admins*", "the app&#39;s global admin roles"}, []string{"Group admin"}},
		"group and account": {[]string{"idp-team-a", "idp-acct-b"},
			[]string{"Group admin", `href="/?group=team-a"`, "Account admin", `href="/setups?account=444455556666"`, "*idp-acct-b*", "is an admin role of account 444455556666"},
			[]string{"Global admin", "<b>Setup admin</b>"}},
		"setup": {[]string{"idp-setup-b1"}, []string{"<b>Setup admin</b>", `href="/setups/444455556666/b1"`}, []string{"<b>Account admin</b>"}},
		"none":  {[]string{"nobody"}, []string{`id="pf-none"`, "No access.", "Send the ARN above"}, []string{`<aside`, "Your access</h3>\n<div class=\"scroll\">"}},
	} {
		t.Run(name, func(t *testing.T) {
			ck := signIn(t, c.roles...)
			code, body, _ := a.get(t, "/profile", ck)
			if code != http.StatusOK {
				t.Fatalf("%d %s", code, body)
			}
			arn := "arn:aws:sts::444455556666:assumed-role/" + strings.Join(c.roles, "&#43;") + "/dev@localhost"
			for _, w := range append(c.want, `<code id="pf-arn">`+arn+`</code>`, `<dd id="pf-session">dev@localhost</dd>`, `action="/logout"`, `id="pf-expires"`) {
				if !strings.Contains(body, w) {
					t.Errorf("missing %q", w)
				}
			}
			for _, w := range append(c.not, ck.Value, "AKIA", "ASIA", "Security-Token") {
				if strings.Contains(body, w) {
					t.Errorf("shows %q", w)
				}
			}
		})
	}
	if code, _, h := a.get(t, "/profile", nil); code != http.StatusFound || !strings.HasPrefix(h.Get("Location"), "/login") {
		t.Fatalf("signed out: %d", code)
	}
}

func TestProfileOf(t *testing.T) {
	arn := "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_FleetAdmin_0a1b2c3d4e5f6a7b/achen@example.com"
	c, _ := fleet.ParseCaller(arn)
	p := &auth.Principal{ARN: arn, IssuedAt: now.Add(-time.Hour).Unix(), Expires: now.Add(7*time.Hour + 12*time.Minute).Unix()}
	pp := profileOf(p, c, []data.Grant{{Tier: data.TierUser, Scope: "111122223333/dev", Rule: "bedrock-user-dev-"}}, map[string]string{"111122223333": "platform"}, now)
	if pp.PermissionSet != "FleetAdmin" || pp.Account != "platform (111122223333)" || pp.Kind != "IAM role" || pp.Session != "achen@example.com" ||
		pp.MatchARN != "arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_0a1b2c3d4e5f6a7b" || pp.ExpiresIn != "7 h 12 min" || pp.SignedIn == "" {
		t.Fatalf("%+v", pp)
	}
	if g := pp.Grants[0]; g.Tier != "Bedrock user" || g.Href != "/me" || g.Rule != "bedrock-user-dev-*" {
		t.Fatalf("%+v", g)
	}
	for d, want := range map[time.Duration]string{0: "expired", 30 * time.Second: "less than a minute", 5 * time.Minute: "5 min", 2 * time.Hour: "2 h"} {
		if got := left(d); got != want {
			t.Errorf("%v: %q", d, got)
		}
	}
}

// TestChartsMatchAcrossDashboards guards against drift: My usage's charts are the admin
// dashboard's, so both cards have the same structure, toggles and fallback table.
func TestChartsMatchAcrossDashboards(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	snap.Reports[1].People[0].Role = "bedrock-user-b1-bsmith"
	snap.Reports[1].People[0].LimitUSD = 50
	snap.Usage["2026-05"][fleet.Key(testAccount, "b1")].People = []usage.FleetPerson{{Role: "bedrock-user-b1-bsmith", TrackedUSD: 12.5,
		Days: []usage.DayUSD{{Date: "2026-05-01", USD: 5}, {Date: "2026-05-02", USD: 7.5}}}}
	snap.Usage["2026-04"][fleet.Key(testAccount, "b1")] = &usage.FleetUsage{Account: testAccount, ID: "b1", Month: "2026-04",
		People: []usage.FleetPerson{{Role: "bedrock-user-b1-bsmith", TrackedUSD: 8}}}
	a.data.snap = snap
	_, admin, _ := a.get(t, "/", signIn(t, "idp-admins"))
	_, me, _ := a.get(t, "/me", signIn(t, "bedrock-user-b1-bsmith"))
	for _, kind := range []string{"spend", "trend"} {
		x, y := chartSkeleton(t, admin, kind), chartSkeleton(t, me, kind)
		if x != y {
			t.Errorf("%s chart differs:\n/   %s\n/me %s", kind, x, y)
		}
	}
	if !strings.Contains(me, `id="me-data"`) || !strings.Contains(me, `&#34;limit&#34;:50`) && !strings.Contains(me, `"limit":50`) {
		t.Errorf("/me has no chart data with the limit")
	}
	// The Month picker, with Back to current month for a past month.
	_, admin, _ = a.get(t, "/?month=2026-04", signIn(t, "idp-admins"))
	_, me, _ = a.get(t, "/me?month=2026-04", signIn(t, "bedrock-user-b1-bsmith"))
	if x, y := pickerSkeleton(t, admin), pickerSkeleton(t, me); x != y {
		t.Errorf("Month picker differs:\n/   %s\n/me %s", x, y)
	}
}

var (
	pickerRE = regexp.MustCompile(`(?s)<form class="filters" method="get" action="[^"]*" data-autosubmit>\s*<div class="field monthpick"><label for="f-month">Month</label><div class="joined"><select id="f-month" name="month">.*?</select>(<a class="btn ghost backcur" data-month="reset" href="[^"]*" aria-label="Back to current month" title="Back to current month">)?`)
	optionRE = regexp.MustCompile(`<option value="[^"]*"( selected)?>[^<]*</option>`)
)

// pickerSkeleton is a page's Month picker without its months: one option, the selected one, kept.
func pickerSkeleton(t *testing.T, body string) string {
	t.Helper()
	m := pickerRE.FindString(body)
	if m == "" || !strings.Contains(m, "Back to current month") {
		t.Fatalf("no Month picker with Back to current month")
	}
	m = regexp.MustCompile(`\s*(action|href)="[^"]*"|\n`).ReplaceAllString(m, "")
	return optionRE.ReplaceAllStringFunc(m, func(o string) string {
		if strings.Contains(o, " selected>") {
			return "<option selected>"
		}
		return ""
	})
}

func TestMyUsagePastMonth(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	snap.Reports[1].People[0].Role = "bedrock-user-b1-bsmith"
	snap.Reports[1].People[0].LimitUSD = 50
	b1 := fleet.Key(testAccount, "b1")
	snap.Usage["2026-05"][b1].People = []usage.FleetPerson{{Role: "bedrock-user-b1-bsmith", TrackedUSD: 12.5,
		Models: []usage.Amount{{Key: "claude-sonnet-4", USD: 12.5}}}}
	snap.Usage["2026-04"][b1] = &usage.FleetUsage{Month: "2026-04", People: []usage.FleetPerson{{Role: "bedrock-user-b1-bsmith", TrackedUSD: 8,
		Days:   []usage.DayUSD{{Date: "2026-04-02", USD: 3}, {Date: "2026-04-09", USD: 5}},
		Models: []usage.Amount{{Key: "nova-pro", USD: 8}}}}}
	a.data.snap = snap
	c := signIn(t, "bedrock-user-b1-bsmith")
	_, body, _ := a.get(t, "/me?month=2026-04", c)
	for _, want := range []string{`<option value="2026-04" selected>`, `<option value="2026-05">`, "Back to current month",
		"Spend in Apr 2026", "$8.00", "Days with usage", "of 30 days in Apr 2026", "Monthly limit now", "past limits aren't kept", "Status now",
		"Models in Apr 2026", "nova-pro", `data-monthlink="/me?"`, `<tr class="sel" aria-current="true"><td data-v="202604"><a href="/me?month=2026-04">`,
		`href="/profile?month=2026-04"`} {
		if !strings.Contains(body, want) {
			t.Errorf("/me?month=2026-04: no %q", want)
		}
	}
	for _, not := range []string{"claude-sonnet-4", "End-of-month forecast", "&#34;limit&#34;", `"limit":`, "left</div>"} {
		if strings.Contains(body, not) {
			t.Errorf("/me?month=2026-04 shows %q", not)
		}
	}
	// A month the app can't show: a note, and the current month.
	for _, bad := range []string{"2026-13", "2027-01", "x"} {
		_, body, _ = a.get(t, "/me?month="+bad, c)
		if !strings.Contains(body, "Can&#39;t show month") || !strings.Contains(body, `<option value="2026-05" selected>`) || !strings.Contains(body, "claude-sonnet-4") {
			t.Errorf("/me?month=%s: no note, or not the current month", bad)
		}
	}
}

var (
	cardRE  = regexp.MustCompile(`(?s)<div class="card chart[^"]*" data-chart="(\w+)".*?<div class="plot"`)
	classRE = regexp.MustCompile(`<(\w+)[^>]*?\sclass="([^"]*)"|data-(mode|view|v)="?(\w*)`)
)

// chartSkeleton is the kind chart's header and toggles as tags and classes: what makes it look and
// behave the same, without its links, text or ids.
func chartSkeleton(t *testing.T, body, kind string) string {
	t.Helper()
	for _, m := range cardRE.FindAllStringSubmatch(body, -1) {
		if m[1] != kind {
			continue
		}
		var out []string
		for _, x := range classRE.FindAllStringSubmatch(m[0], -1) {
			out = append(out, strings.Join(x[1:], ":"))
		}
		return strings.Join(out, " ")
	}
	t.Fatalf("no %s chart", kind)
	return ""
}

func TestMeCharts(t *testing.T) {
	now := time.Date(2026, 5, 3, 12, 0, 0, 0, time.UTC)
	f := 40.0
	m := &data.Me{Month: "2026-05", Live: true, Tracked: true, LimitUSD: 50, ForecastUSD: &f, PrevMonth: "2026-04",
		Days:     []fleet.DayUsage{{Date: "2026-05-01", TrackedUSD: 2}, {Date: "2026-05-02", TrackedUSD: 3}},
		PrevDays: []fleet.DayUsage{{Date: "2026-04-01", TrackedUSD: 1}},
		Months:   []data.MonthUSD{{Month: "2026-04", USD: 1}, {Month: "2026-05", USD: 5}}}
	c := meCharts(m, now)
	if len(c.Series) != 2 || c.Series[0].Name != "May 2026" || *c.Series[0].Cumul[1] != 5 || c.Series[1].Month != "2026-04" {
		t.Errorf("series = %+v", c.Series)
	}
	if c.Limit == nil || *c.Limit != 50 || c.Forecast == nil || c.Forecast.To != 40 || c.TrendForecast != &f {
		t.Errorf("limit %v, forecast %+v", c.Limit, c.Forecast)
	}
	if len(c.Trend) != 2 || c.Trend[0].Partial || !c.Trend[1].Partial {
		t.Errorf("trend = %+v", c.Trend)
	}
	// Not billed yet: the month is named, without days or a forecast; no limit, no line.
	c = meCharts(&data.Me{Month: "2026-05", PrevMonth: "2026-04", PrevDays: m.PrevDays}, now)
	if len(c.Series) != 2 || c.Series[0].Daily != nil || c.Forecast != nil || c.Limit != nil {
		t.Errorf("pending = %+v", c)
	}
	// A past month: it against the month before, no forecast, and no limit line, as the app keeps
	// no past limits; the trend still runs to the current month, the picked month highlighted.
	c = meCharts(&data.Me{Month: "2026-04", Tracked: true, LimitUSD: 50, PrevMonth: "2026-03", Days: m.PrevDays, Months: m.Months}, now)
	if len(c.Series) != 1 || c.Series[0].Month != "2026-04" || c.Forecast != nil || c.Limit != nil || c.TrendForecast != nil || c.Month != "2026-04" || len(c.Trend) != 2 {
		t.Errorf("past = %+v", c)
	}
}

func TestMeBannerCountsOnlyVsMissingRole(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	// Counts-only setup: onboarded users, no people list in report or usage.
	snap.Reports = append(snap.Reports, fleet.Report{
		Account:    testAccount,
		ID:         "co",
		Region:     "us-west-2",
		Month:      "2026-05",
		ReportedAt: now.Add(-time.Hour),
		Users:      fleet.Counts{Onboarded: 24, SetUp: 11},
	})
	a.data.snap = snap

	// 1. Counts-only setup: banner says setup sends counts only, KPIs don't claim $0.00 or "not set up",
	// and Monthly trend does not say "Last 0 months".
	code, body, _ := a.get(t, "/me", signIn(t, "bedrock-user-co-dko"))
	if code != http.StatusOK {
		t.Fatalf("counts-only /me: %d", code)
	}
	for _, want := range []string{
		"Your setup sends the fleet counts only, not each person&#39;s usage, so your own usage isn&#39;t available.",
		"Not sent by your setup",
		"Not available: your setup sends counts only.",
		"Spend per month",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("counts-only /me missing %q", want)
		}
	}
	for _, bad := range []string{
		"Your role isn&#39;t in your setup&#39;s latest report yet",
		"Run <code>bedrock setup</code>",
		"Last 0 months",
	} {
		if strings.Contains(body, bad) {
			t.Errorf("counts-only /me should not contain %q", bad)
		}
	}

	// 2. Setup that reports people, but this role isn't in it yet: keeps the "not in latest report yet" banner.
	code, body, _ = a.get(t, "/me", signIn(t, "bedrock-user-b1-newuser"))
	if code != http.StatusOK {
		t.Fatalf("missing-role /me: %d", code)
	}
	if !strings.Contains(body, "Your role isn&#39;t in your setup&#39;s latest report yet") {
		t.Errorf("missing-role /me should keep missing-role banner")
	}
	if strings.Contains(body, "sends the fleet counts only") {
		t.Errorf("missing-role /me should not claim counts only")
	}
}

func TestErrorPageDoesNotCarryInvalidFilters(t *testing.T) {
	a := newApp(t)
	code, body, _ := a.get(t, "/setups?account=12", signIn(t, "idp-admins"))
	if code != http.StatusBadRequest {
		t.Fatalf("/setups?account=12: got %d, want 400", code)
	}
	if strings.Contains(body, `class="filterbar"`) {
		t.Errorf("400 error page should not render filterbar for invalid filter")
	}
	if strings.Contains(body, `href="/products?account=12"`) || strings.Contains(body, `href="/users?account=12"`) {
		t.Errorf("400 error page should not carry invalid filter into nav links")
	}
}

func TestEmptyChartsOmitTogglesAndShowEmptyState(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	// Add a setup with a report but no usage files, matching the all-zero trend case.
	snap.Reports = append(snap.Reports, fleet.Report{
		Account:    testAccount,
		ID:         "empty-setup",
		Region:     "eu-central-1",
		ReportedAt: now.Add(-time.Hour),
		Users:      fleet.Counts{Onboarded: 3},
	})
	a.data.snap = snap
	c := signIn(t, "idp-admins")

	// Overview filtered to empty-setup: all three chart cards show empty states and omit Chart/Table toggles.
	code, body, _ := a.get(t, "/?id=empty-setup", c)
	if code != http.StatusOK {
		t.Fatalf("/?id=empty-setup: %d", code)
	}
	for _, want := range []string{
		`<p class="empty">No daily spend in this period.</p>`,
		`<p class="empty">No monthly spend in this period.</p>`,
		`<p class="empty">No model usage yet.</p>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/?id=empty-setup missing %q", want)
		}
	}
	if strings.Contains(body, `data-view`) {
		t.Errorf("/?id=empty-setup should omit Chart/Table toggles when charts have no data")
	}

	// Setup detail page for empty-setup: Daily spend card shows empty state and omits toggles.
	code, body, _ = a.get(t, "/setups/"+testAccount+"/empty-setup", c)
	if code != http.StatusOK {
		t.Fatalf("setup detail: %d", code)
	}
	if !strings.Contains(body, `<p class="empty">No daily spend in this period.</p>`) {
		t.Errorf("setup detail missing empty state for Daily spend")
	}
	if strings.Contains(body, `data-view`) {
		t.Errorf("setup detail should omit Chart/Table toggle when Daily spend has no data")
	}

	// Overview with data still renders Chart/Table toggles.
	code, body, _ = a.get(t, "/", c)
	if code != http.StatusOK {
		t.Fatalf("/: %d", code)
	}
	if !strings.Contains(body, `data-view`) {
		t.Errorf("/ should render Chart/Table toggles when charts have data")
	}
}

func TestSetupDisplayIDAcrossPages(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	snap.Reports = append(snap.Reports, fleet.Report{
		Account:    testAccount,
		ID:         "rancherqa",
		DisplayID:  "rancher-qa",
		Region:     "us-west-2",
		Status:     fleet.StatusActive,
		ReportedAt: now.Add(-time.Hour),
		Users:      fleet.Counts{Onboarded: 2},
	})
	snap.Groups = append(snap.Groups, fleet.Group{
		Name:    "qa-team",
		Members: []string{testAccount + "/rancherqa"},
	})
	a.data.snap = snap
	c := signIn(t, "idp-admins")

	// Filter with display spelling and underscore spelling both match canonical rancherqa and render rancher-qa.
	for _, u := range []string{"/?id=rancher-qa", "/?id=rancher_qa", "/setups?id=rancher-qa"} {
		code, body, _ := a.get(t, u, c)
		if code != http.StatusOK {
			t.Fatalf("%s: got %d", u, code)
		}
		if !strings.Contains(body, "rancher-qa") {
			t.Errorf("%s: missing display id rancher-qa", u)
		}
	}

	// Setup detail accepts both display and canonical paths, renders display title and AWS resource ID.
	for _, u := range []string{"/setups/" + testAccount + "/rancher-qa", "/setups/" + testAccount + "/rancherqa"} {
		code, body, _ := a.get(t, u, c)
		if code != http.StatusOK {
			t.Fatalf("%s: got %d", u, code)
		}
		if !strings.Contains(body, "rancher-qa") || !strings.Contains(body, "rancherqa") {
			t.Errorf("%s: want both display id rancher-qa and canonical id rancherqa", u)
		}
	}

	// Groups page shows display spelling for canonical member.
	code, body, _ := a.get(t, "/groups", c)
	if code != http.StatusOK || !strings.Contains(body, testAccount+"/rancher-qa") {
		t.Errorf("/groups: code=%d missing %s/rancher-qa", code, testAccount)
	}

	// Search API finds the setup by either display or canonical spelling.
	for _, q := range []string{"rancher-qa", "rancherqa"} {
		code, body, _ := a.get(t, "/api/search?q="+q, c)
		if code != http.StatusOK || !strings.Contains(body, `"rancher-qa"`) || !strings.Contains(body, "rancherqa") {
			t.Errorf("/api/search?q=%s: code=%d body=%s", q, code, body)
		}
	}
}

func TestPrincipalChipsAndNoARNLeak(t *testing.T) {
	a := newApp(t)
	// team-a has member account 111122223333; add a setup-scoped member 222233334444/s1 as well.
	// Readers span:
	//   - member account (111122223333) SSO role + IAM user (in scope for team-a group admin)
	//   - setup-scoped member account (222233334444) IAM user with same username (in scope)
	//   - viewer's own account (testAccount = 444455556666) SSO role with same permission set (in scope)
	//   - out-of-scope account (777788889999) SSO role + IAM user (must NOT leak account or ARN)
	const (
		memberAcct   = "111122223333"
		setupMemAcct = "222233334444"
		outsideAcct  = "777788889999"
	)
	memberSSO := "arn:aws:iam::" + memberAcct + ":role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_AdminAccess_1111aaaa"
	viewerSSO := "arn:aws:iam::" + testAccount + ":role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_AdminAccess_0a1b2c3d"
	outsideSSO := "arn:aws:iam::" + outsideAcct + ":role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_CentralOps_9999ffff"
	memberUser := "arn:aws:iam::" + memberAcct + ":user/dko"
	setupMemUser := "arn:aws:iam::" + setupMemAcct + ":user/dko"
	outsideUser := "arn:aws:iam::" + outsideAcct + ":user/central-bot"

	a.data.snap.Groups[0].Members = append(a.data.snap.Groups[0].Members, setupMemAcct+"/s1")
	a.data.snap.Groups[0].Readers = append(a.data.snap.Groups[0].Readers, memberSSO, viewerSSO, outsideSSO, memberUser, setupMemUser, outsideUser)
	globalC := signIn(t, "idp-admins")
	groupC := signIn(t, "idp-team-a")

	// Global admin sees account IDs and click-to-copy ARNs for every reader on /groups, /?group=team-a, and /access.
	for _, path := range []string{"/groups", "/?group=team-a", "/access"} {
		code, body, _ := a.get(t, path, globalC)
		if code != http.StatusOK {
			t.Fatalf("%s: %d", path, code)
		}
		for _, want := range []string{
			"AdminAccess (SSO) · " + memberAcct,
			"AdminAccess (SSO) · " + testAccount,
			"CentralOps (SSO) · " + outsideAcct,
			"dko · user · " + memberAcct,
			"dko · user · " + setupMemAcct,
			"central-bot · user · " + outsideAcct,
			`data-copy-text="` + memberSSO + `"`,
			`data-copy-text="` + viewerSSO + `"`,
			`data-copy-text="` + outsideSSO + `"`,
			`data-copy-text="` + memberUser + `"`,
			`data-copy-text="` + setupMemUser + `"`,
			`data-copy-text="` + outsideUser + `"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("global %s: missing %q", path, want)
			}
		}
	}

	// Group admin sees account IDs + click-to-copy ARNs for in-scope readers (member accounts and
	// viewer's own account), differentiating identically named SSO roles and IAM users, while
	// out-of-scope readers render as plain <span class="admin-tag"> with no account ID or ARN.
	for _, path := range []string{"/groups", "/?group=team-a"} {
		code, body, _ := a.get(t, path, groupC)
		if code != http.StatusOK {
			t.Fatalf("group admin %s: %d", path, code)
		}
		for _, want := range []string{
			"AdminAccess (SSO) · " + memberAcct,
			"AdminAccess (SSO) · " + testAccount,
			"dko · user · " + memberAcct,
			"dko · user · " + setupMemAcct,
			`data-copy-text="` + memberSSO + `"`,
			`data-copy-text="` + viewerSSO + `"`,
			`data-copy-text="` + memberUser + `"`,
			`data-copy-text="` + setupMemUser + `"`,
			`<span class="admin-tag">CentralOps (SSO)</span>`,
			`<span class="admin-tag">central-bot · user</span>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("group admin %s: missing %q", path, want)
			}
		}
		for _, leak := range []string{outsideAcct, outsideSSO, outsideUser, "CentralOps (SSO) ·", "central-bot · user ·"} {
			if strings.Contains(body, leak) {
				t.Errorf("group admin %s: leaked out-of-scope %q", path, leak)
			}
		}
	}

	// Account dropdown includes a quick "Copy ARN" button with the signed-in user's own STS ARN.
	for _, tc := range []struct {
		name   string
		cookie *http.Cookie
		role   string
	}{
		{"global", globalC, "idp-admins"},
		{"group", groupC, "idp-team-a"},
	} {
		code, body, _ := a.get(t, "/", tc.cookie)
		if code != http.StatusOK {
			t.Fatalf("%s /: %d", tc.name, code)
		}
		side := body[strings.Index(body, `id="acct-menu"`):strings.Index(body, "</aside>")]
		wantARN := "arn:aws:sts::" + testAccount + ":assumed-role/" + tc.role + "/dev@localhost"
		if !strings.Contains(side, `class="item menu-copy" data-copy-text="`+wantARN+`"`) || !strings.Contains(side, "Copy ARN") {
			t.Errorf("%s account menu missing Copy ARN button for %q:\n%s", tc.name, wantARN, side)
		}
	}

	// CSV export on /groups keeps full ARNs for global admin, and omits out-of-scope ARNs for group admin.
	code, csvBody, _ := a.get(t, "/groups?format=csv", globalC)
	if code != http.StatusOK || !strings.Contains(csvBody, outsideSSO) || !strings.Contains(csvBody, memberSSO) {
		t.Errorf("global /groups?format=csv: code=%d missing full ARNs", code)
	}
	code, groupCSV, _ := a.get(t, "/groups?format=csv", groupC)
	if code != http.StatusOK || !strings.Contains(groupCSV, memberSSO) || strings.Contains(groupCSV, outsideAcct) || strings.Contains(groupCSV, outsideSSO) {
		t.Errorf("group /groups?format=csv: code=%d bad scope filtering:\n%s", code, groupCSV)
	}
}

func TestDashboardBySetupCardAndLayoutTweaks(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	// Give a1 a display ID and add 10 more setups (12 total) + 12 products so top-10 capping is exercised.
	snap.Reports[0].DisplayID = "team-a1"
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("extra%02d", i)
		snap.Reports = append(snap.Reports, fleet.Report{
			Account:    testAccount,
			ID:         id,
			DisplayID:  fmt.Sprintf("extra-%02d", i),
			Region:     "us-west-2",
			Status:     fleet.StatusActive,
			ReportedAt: now.Add(-time.Hour),
			Users:      fleet.Counts{Onboarded: 1},
		})
		usd := float64(100 - i)
		p := usage.FleetProduct{
			Product: fmt.Sprintf("prod-%02d", i), ActiveUsers: 1, Onboarded: 1, TrackedUSD: usd,
			Regions: []usage.FleetSlice{{Key: "us-east-1", ActiveUsers: 1, TrackedUSD: usd}},
		}
		snap.Usage["2026-05"][fleet.Key(testAccount, id)] = &usage.FleetUsage{
			Schema: 1, Account: testAccount, ID: id, Month: "2026-05", AsOf: now.Format(time.RFC3339),
			Days:     []usage.FleetDay{{Date: "2026-05-02", ActiveUsers: 1, TrackedUSD: usd, Products: []usage.FleetProduct{p}}},
			Products: []usage.FleetProduct{p},
		}
	}
	a.data.snap = snap
	globalC := signIn(t, "idp-admins")
	groupC := signIn(t, "idp-team-a")

	// Global admin: By setup card renders top 10 of 12, ordered by spend, with display IDs, links, and "new" badge.
	code, page, _ := a.get(t, "/", globalC)
	if code != http.StatusOK {
		t.Fatalf("/: %d", code)
	}
	for _, want := range []string{
		`id="card-by-setup"`,
		`Top 10 of 12 · `,
		`href="/setups/444455556666/extra01?month=2026-05"`,
		`>extra-01</a>`,
		`class="n delta bad">new</span>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("/: missing %q", want)
		}
	}
	// /api/dashboard exposes by_setup capped to 10 rows, sorted descending by spend.
	var api struct {
		BySetup  []breakRow `json:"by_setup"`
		Products []breakRow `json:"products"`
	}
	code, raw, _ := a.get(t, "/api/dashboard", globalC)
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &api) != nil {
		t.Fatalf("/api/dashboard: %d %s", code, raw)
	}
	if len(api.BySetup) != breakCardLimit {
		t.Errorf("by_setup len = %d, want %d", len(api.BySetup), breakCardLimit)
	}
	if api.BySetup[0].Key != "extra-01" || !api.BySetup[0].New || api.BySetup[0].USD < api.BySetup[1].USD {
		t.Errorf("by_setup[0..1] = %+v", api.BySetup[:2])
	}
	if len(api.Products) != breakCardLimit {
		t.Errorf("products len = %d, want %d", len(api.Products), breakCardLimit)
	}

	// Group admin of team-a only sees team-a's setup (team-a1) in By setup, never extra-01 or b1.
	code, raw, _ = a.get(t, "/api/dashboard", groupC)
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &api) != nil {
		t.Fatalf("group /api/dashboard: %d", code)
	}
	if len(api.BySetup) != 1 || api.BySetup[0].Key != "team-a1" {
		t.Errorf("group admin by_setup = %+v, want only team-a1", api.BySetup)
	}

	// When no setup splits by region, By region called from collapses to a compact notice instead of a card.
	for _, m := range snap.Usage {
		for _, u := range m {
			for i := range u.Products {
				u.Products[i].Regions = nil
			}
		}
	}
	code, page, _ = a.get(t, "/", globalC)
	if code != http.StatusOK {
		t.Fatalf("unsplit /: %d", code)
	}
	if strings.Contains(page, `id="card-by-region"`) {
		t.Errorf("unsplit /: should not render full #card-by-region card")
	}
	if !strings.Contains(page, `id="region-collapsed"`) || !strings.Contains(page, "No setup splits its spend by region called from.") {
		t.Errorf("unsplit /: missing compact #region-collapsed notice")
	}
}

func TestDefaultAccountRolesWeb(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	snap.DefaultAccountRoles = []string{"AWSReservedSSO_AWSAdministratorAccess_*"}
	a.data.snap = snap

	// Global admin sees configured default account admin roles on /access.
	globalC := signIn(t, "idp-admins")
	code, body, _ := a.get(t, "/access", globalC)
	if code != http.StatusOK {
		t.Fatalf("/access: %d", code)
	}
	for _, want := range []string{`id="access-default-accounts"`, "Default account admin roles", "AWSReservedSSO_AWSAdministratorAccess_*"} {
		if !strings.Contains(body, want) {
			t.Errorf("/access missing %q", want)
		}
	}

	// Sign in as a default-matching SSO admin role in account 111122223333, which reports (a1)
	// and has NO explicit AccountAdmin entry in snapshot().
	signInAcct := func(acct, roleName string) *http.Cookie {
		t.Helper()
		au, err := auth.New(auth.Config{
			BaseURL: "http://127.0.0.1", SessionSecret: secret, Log: quiet,
			DevRole: "arn:aws:iam::" + acct + ":role/" + roleName,
			STS:     &auth.Verifier{}, Tickets: &tickets{},
			Authorize: func(c fleet.Caller, view weblogin.View) (string, string) {
				ac := data.Resolve(c, globalRoles, a.data.snap.Groups, a.data.snap.Accounts, a.data.snap.Reports, a.data.snap.DefaultAccountRoles)
				if !ac.Any() {
					return "", ""
				}
				ac, deny := data.Narrow(ac, c, a.data.snap.Groups, view)
				if !ac.Any() {
					return "", deny
				}
				return ac.Roles(), ""
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		au.Routes(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/login", nil))
		for _, ck := range rec.Result().Cookies() {
			if ck.Name == "bedrock-fleet" && ck.Value != "" {
				return ck
			}
		}
		return nil
	}

	defC := signInAcct("111122223333", "AWSReservedSSO_AWSAdministratorAccess_0123456789abcdef")
	if defC == nil {
		t.Fatal("default account admin sign-in failed")
	}
	code, body, _ = a.get(t, "/", defC)
	if code != http.StatusOK || !strings.Contains(body, "111122223333") || strings.Contains(body, "bsmith") {
		t.Fatalf("default account admin /: code=%d\n%s", code, body)
	}
	code, body, _ = a.get(t, "/profile", defC)
	if code != http.StatusOK || !strings.Contains(body, "a default account admin role") || !strings.Contains(body, "AWSReservedSSO_AWSAdministratorAccess_*") {
		t.Fatalf("default account admin /profile: code=%d\n%s", code, body)
	}

	// Account 444455556666 HAS an explicit AccountAdmin entry in snapshot(): default role does NOT grant access.
	ck4 := signInAcct("444455556666", "AWSReservedSSO_AWSAdministratorAccess_0123456789abcdef")
	if code, body, _ := a.get(t, "/", ck4); code != http.StatusForbidden || !strings.Contains(body, "bedrock-fleet account default") {
		t.Fatalf("explicit-mapped account should get 403, got %d\n%s", code, body)
	}
}

func TestSessionViewNarrowing(t *testing.T) {
	snap := snapshot()
	// Add a second setup (a2) in account 111122223333 so partial-account view has 1 of 2 setups,
	// plus a group with only 111122223333/a1 as a member.
	snap.Reports = append(snap.Reports, fleet.Report{
		Schema: 1, Account: "111122223333", ID: "a2", Region: "us-east-1", Product: "app-b", Status: fleet.StatusActive, ReportedAt: now.Add(-time.Hour), Month: "2026-05", SpendUSD: 25,
		AdminRoles: []string{"arn:aws:iam::111122223333:role/apply-a2"},
	})
	snap.Accounts = append(snap.Accounts, fleet.AccountAdmin{
		Schema:  1,
		Account: "111122223333",
		Roles:   []string{"arn:aws:iam::111122223333:role/acct-whole"},
		Setups:  map[string]fleet.SetupAdmins{"a1": {Roles: []string{"arn:aws:iam::111122223333:role/acct-partial"}}},
	})

	// Fake STS endpoint returning an assumed-role ARN keyed by the access key ID.
	identities := map[string]struct{ acct, arn string }{
		"AKIDGLOBAL":  {testAccount, "arn:aws:sts::" + testAccount + ":assumed-role/idp-admins/global@example.com"},
		"AKIDGROUP":   {testAccount, "arn:aws:sts::" + testAccount + ":assumed-role/idp-team-a/group@example.com"},
		"AKIDWHOLE":   {"111122223333", "arn:aws:sts::111122223333:assumed-role/acct-whole/whole@example.com"},
		"AKIDPARTIAL": {"111122223333", "arn:aws:sts::111122223333:assumed-role/acct-partial/partial@example.com"},
		"AKIDAPPLY":   {"111122223333", "arn:aws:sts::111122223333:assumed-role/apply-a2/apply@example.com"},
		"AKIDUSER":    {"111122223333", "arn:aws:sts::111122223333:assumed-role/bedrock-user-a1-alice/alice@example.com"},
	}
	stsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authz := r.Header.Get("Authorization")
		for k, id := range identities {
			if strings.Contains(authz, "Credential="+k+"/") {
				_, _ = fmt.Fprintf(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>%s</Arn><UserId>AROA:test</UserId><Account>%s</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, id.arn, id.acct)
				return
			}
		}
		http.Error(w, "unknown key", http.StatusForbidden)
	}))
	defer stsSrv.Close()

	k := &tickets{}
	var handler http.Handler
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()

	au, err := auth.New(auth.Config{
		BaseURL: ts.URL, SessionSecret: secret, Log: quiet,
		STS:     &auth.Verifier{Endpoint: stsSrv.URL, Nonces: k, Now: func() time.Time { return now }},
		Tickets: k, Now: func() time.Time { return now },
		Authorize: func(c fleet.Caller, view weblogin.View) (string, string) {
			ac := data.Resolve(c, globalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles)
			if !ac.Any() {
				return "", ""
			}
			ac, deny := data.Narrow(ac, c, snap.Groups, view)
			if !ac.Any() {
				return "", deny
			}
			return ac.Roles(), ""
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Auth: au, Data: &fakeData{snap: snap}, GlobalRoles: globalRoles, Log: quiet, Now: func() time.Time { return now }}
	handler = srv.Handler()
	a := &app{srv: ts}

	signIn := func(akid string, v *weblogin.View) (*http.Cookie, error) {
		cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider(akid, "secret", "")}
		cl := &weblogin.Client{HTTP: ts.Client(), Now: func() time.Time { return now }}
		res, err := cl.LoginView(context.Background(), cfg, ts.URL, v)
		if err != nil {
			return nil, err
		}
		noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := noRedir.Get(res.URL)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		for _, ck := range resp.Cookies() {
			if strings.HasPrefix(ck.Name, "bedrock-fleet") && ck.Value != "" {
				return ck, nil
			}
		}
		return nil, errors.New("no session cookie")
	}

	// 1. Global admin signing in with ViewSetup (bedrock-admin web login): sees only that setup,
	// no groups (/groups is 403), no View-as-group switcher, and /profile shows the session view.
	ckSetup, err := signIn("AKIDGLOBAL", &weblogin.View{Kind: weblogin.ViewSetup, Account: "111122223333", ID: "a1"})
	if err != nil {
		t.Fatalf("global setup sign-in: %v", err)
	}
	if code, body, _ := a.get(t, "/setups", ckSetup); code != http.StatusOK || !strings.Contains(body, "/setups/111122223333/a1") || strings.Contains(body, "/setups/111122223333/a2") || strings.Contains(body, "menu-viewas-group") {
		t.Fatalf("global setup /setups: code=%d body=%s", code, body)
	}
	if code, _, _ := a.get(t, "/groups", ckSetup); code != http.StatusForbidden {
		t.Fatalf("global setup /groups: got %d, want 403", code)
	}
	if code, body, _ := a.get(t, "/profile", ckSetup); code != http.StatusOK || !strings.Contains(body, "Session view:") || !strings.Contains(body, "Setup a1") || !strings.Contains(body, "Setup: 111122223333/a1") || strings.Contains(body, "Account admin: 111122223333/a1") {
		t.Fatalf("global setup /profile: code=%d body=%s", code, body)
	}

	// 2. Partial account admin (only 111122223333/a1) signing in with ViewFleet (bedrock-fleet web login):
	// allowed, shows only a1, displays "You can see 1 of 2 setups in this account.", and hides /groups.
	ckPartial, err := signIn("AKIDPARTIAL", &weblogin.View{Kind: weblogin.ViewFleet})
	if err != nil {
		t.Fatalf("partial account fleet sign-in: %v", err)
	}
	if code, body, _ := a.get(t, "/setups", ckPartial); code != http.StatusOK || !strings.Contains(body, "/setups/111122223333/a1") || strings.Contains(body, "/setups/111122223333/a2") || !strings.Contains(body, "You can see 1 of 2 setups in this account.") {
		t.Fatalf("partial account /setups: code=%d body=%s", code, body)
	}
	if code, _, _ := a.get(t, "/groups", ckPartial); code != http.StatusForbidden {
		t.Fatalf("partial account /groups: got %d, want 403", code)
	}

	// 3. Whole account admin (111122223333) signing in with ViewFleet (bedrock-fleet web login):
	// sees both a1 and a2 with no partial-account notice, and hides /groups.
	ckWhole, err := signIn("AKIDWHOLE", &weblogin.View{Kind: weblogin.ViewFleet})
	if err != nil {
		t.Fatalf("whole account fleet sign-in: %v", err)
	}
	if code, body, _ := a.get(t, "/setups", ckWhole); code != http.StatusOK || !strings.Contains(body, "/setups/111122223333/a1") || !strings.Contains(body, "/setups/111122223333/a2") || strings.Contains(body, "You can see ") {
		t.Fatalf("whole account /setups: code=%d body=%s", code, body)
	}
	if code, _, _ := a.get(t, "/groups", ckWhole); code != http.StatusForbidden {
		t.Fatalf("whole account /groups: got %d, want 403", code)
	}

	// 4. Bedrock user signing in with ViewFleet: denied at sign-in with 403 naming bedrock web login.
	if _, err := signIn("AKIDUSER", &weblogin.View{Kind: weblogin.ViewFleet}); err == nil || !strings.Contains(err.Error(), "bedrock web login") {
		t.Fatalf("user with ViewFleet: err=%v, want denial naming bedrock web login", err)
	}

	// 5. Group reader signing in with ViewUser (bedrock web login): denied at sign-in with 403 naming bedrock-fleet web login.
	if _, err := signIn("AKIDGROUP", &weblogin.View{Kind: weblogin.ViewUser}); err == nil || !strings.Contains(err.Error(), "bedrock-fleet web login") {
		t.Fatalf("group reader with ViewUser: err=%v, want denial naming bedrock-fleet web login", err)
	}

	// 6. Whole-account admin signing in with ViewSetup: denied with hint naming bedrock-fleet web login.
	if _, err := signIn("AKIDWHOLE", &weblogin.View{Kind: weblogin.ViewSetup, Account: "111122223333", ID: "a1"}); err == nil || !strings.Contains(err.Error(), "bedrock-fleet web login") {
		t.Fatalf("whole-account admin with ViewSetup: err=%v, want denial naming bedrock-fleet web login", err)
	}

	// 7. Apply-recorded setup admin (a2): allowed on ViewSetup (shows Setup admin (from apply) on /profile),
	// denied on ViewFleet with hint naming bedrock-admin web login.
	ckApply, err := signIn("AKIDAPPLY", &weblogin.View{Kind: weblogin.ViewSetup, Account: "111122223333", ID: "a2"})
	if err != nil {
		t.Fatalf("apply setup admin sign-in: %v", err)
	}
	if code, body, _ := a.get(t, "/setups", ckApply); code != http.StatusOK || !strings.Contains(body, "/setups/111122223333/a2") || strings.Contains(body, "/setups/111122223333/a1") {
		t.Fatalf("apply setup admin /setups: code=%d body=%s", code, body)
	}
	if code, body, _ := a.get(t, "/profile", ckApply); code != http.StatusOK || !strings.Contains(body, "Setup admin (from apply)") || !strings.Contains(body, "apply-a2") {
		t.Fatalf("apply setup admin /profile: code=%d body=%s", code, body)
	}
	if _, err := signIn("AKIDAPPLY", &weblogin.View{Kind: weblogin.ViewFleet}); err == nil || !strings.Contains(err.Error(), "bedrock-admin web login") {
		t.Fatalf("apply setup admin with ViewFleet: err=%v, want denial naming bedrock-admin web login", err)
	}

	// 8. /login page displays the three updated headings and one-line hints.
	if code, body, _ := a.get(t, "/login", nil); code != http.StatusOK {
		t.Fatalf("/login: code=%d", code)
	} else {
		for _, want := range []string{
			"Bedrock users",
			"Your own usage and limit, with your personal Bedrock profile.",
			"Setup admins",
			"Your team's setup only: its users and spend.",
			"Fleet, group and account admins",
			"All the setups you oversee: a group's setups, a whole account, or the whole fleet.",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("/login missing %q", want)
			}
		}
	}

	// 9. /access page displays Setup admins (from apply) for global admins.
	ckGlobal, err := signIn("AKIDGLOBAL", &weblogin.View{Kind: weblogin.ViewFleet})
	if err != nil {
		t.Fatalf("global fleet sign-in: %v", err)
	}
	if code, body, _ := a.get(t, "/access", ckGlobal); code != http.StatusOK || !strings.Contains(body, "Setup admins (from apply)") || !strings.Contains(body, "apply-a2") {
		t.Fatalf("global /access missing apply setup admin: code=%d", code)
	}
}

func TestAppliedByVisibility(t *testing.T) {
	snap := snapshot()
	apA := []fleet.Applier{{
		Identity:  "applier-a@example.com",
		ARN:       "arn:aws:iam::111122223333:role/AWSReservedSSO_AWSAdministratorAccess_7a4c2f9e",
		AppliedAt: now.Add(-2 * time.Hour),
		Version:   "v2.7.1",
	}}
	apB := []fleet.Applier{{
		Identity:  "applier-b@example.com",
		ARN:       "arn:aws:iam::444455556666:role/bedrock-ci-deployer",
		AppliedAt: now.Add(-3 * time.Hour),
		Version:   "v2.7.1",
	}}
	snap.Reports[0].AppliedBy = apA
	snap.Reports[1].AppliedBy = apB
	snap.Reports[1].AdminRoles = []string{role("apply-b1")}

	a := newApp(t, func(s *Server) { s.Data = &fakeData{snap: snap} })

	// 1. Global admin: sees Last applied by on detail page, JSON APIs, and /setups CSV, but NOT as an HTML column on /setups.
	cGlobal := signIn(t, "idp-admins")
	if code, body, _ := a.get(t, "/setups/111122223333/a1", cGlobal); code != http.StatusOK || !strings.Contains(body, "Last applied by") || !strings.Contains(body, "applier-a@example.com") || !strings.Contains(body, "AWSAdministratorAccess (SSO)") {
		t.Fatalf("global detail missing Last applied by: code=%d", code)
	}
	if code, body, _ := a.get(t, "/api/setups/111122223333/a1", cGlobal); code != http.StatusOK || !strings.Contains(body, `"applied_by"`) || !strings.Contains(body, "applier-a@example.com") {
		t.Fatalf("global /api/setups missing applied_by: code=%d body=%s", code, body)
	}
	if code, body, _ := a.get(t, "/api/dashboard", cGlobal); code != http.StatusOK || !strings.Contains(body, "applier-a@example.com") {
		t.Fatalf("global /api/dashboard missing applied_by: code=%d", code)
	}
	if code, body, _ := a.get(t, "/setups?format=csv", cGlobal); code != http.StatusOK || !strings.Contains(body, "LAST APPLIED BY") || !strings.Contains(body, "applier-a@example.com") {
		t.Fatalf("global /setups CSV missing LAST APPLIED BY: code=%d\n%s", code, body)
	}
	if code, body, _ := a.get(t, "/setups", cGlobal); code != http.StatusOK || strings.Contains(body, "Last applied by") {
		t.Fatalf("global /setups HTML should not add a Last applied by column: code=%d", code)
	}

	// 2. Group admin: sees Last applied by on setups in their group.
	cGroup := signIn(t, "idp-team-a")
	if code, body, _ := a.get(t, "/setups/111122223333/a1", cGroup); code != http.StatusOK || !strings.Contains(body, "Last applied by") || !strings.Contains(body, "applier-a@example.com") {
		t.Fatalf("group detail missing Last applied by: code=%d", code)
	}
	if code, body, _ := a.get(t, "/setups?format=csv", cGroup); code != http.StatusOK || !strings.Contains(body, "LAST APPLIED BY") || !strings.Contains(body, "applier-a@example.com") {
		t.Fatalf("group /setups CSV missing LAST APPLIED BY: code=%d\n%s", code, body)
	}

	// 3. Account admin & Setup admin: stripped everywhere (HTML, JSON APIs, CSV).
	signInSetup := func(devRole string) *http.Cookie {
		au, err := auth.New(auth.Config{BaseURL: "http://127.0.0.1", SessionSecret: secret, Log: quiet, DevRole: devRole,
			STS: &auth.Verifier{}, Tickets: &tickets{},
			Authorize: func(c fleet.Caller, view weblogin.View) (string, string) {
				ac := data.Resolve(c, globalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles)
				return ac.Roles(), ""
			}})
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		au.Routes(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/login", nil))
		for _, c := range rec.Result().Cookies() {
			if c.Name == "bedrock-fleet" {
				return c
			}
		}
		t.Fatalf("no session for %s", devRole)
		return nil
	}
	for _, tc := range []struct {
		name string
		ck   *http.Cookie
	}{
		{"account", signIn(t, "idp-acct-b")},
		{"setup", signInSetup(role("apply-b1"))},
	} {
		for _, path := range []string{"/setups/444455556666/b1", "/api/setups/444455556666/b1", "/api/dashboard", "/setups?format=json", "/setups?format=csv"} {
			code, body, _ := a.get(t, path, tc.ck)
			if code != http.StatusOK {
				t.Fatalf("%s %s: code=%d", tc.name, path, code)
			}
			for _, leak := range []string{"applier-b@example.com", "applied_by", "Last applied by", "LAST APPLIED BY"} {
				if strings.Contains(body, leak) {
					t.Errorf("%s %s leaked %q", tc.name, path, leak)
				}
			}
		}
	}

	// 4. Bedrock user: /me never leaks applied_by.
	cUser := signIn(t, "bedrock-user-b1-carol")
	if code, body, _ := a.get(t, "/me", cUser); code != http.StatusOK || strings.Contains(body, "applier-b@example.com") || strings.Contains(body, "applied_by") {
		t.Fatalf("user /me leaked applied_by: code=%d", code)
	}

	// 5. Hybrid caller (group team-a for a1 + account 444455556666 for b1 outside team-a):
	// sees applied_by on a1, NEVER on b1 across HTML, JSON APIs, and CSV.
	cHybrid := signIn(t, "idp-team-a", "idp-acct-b")
	if code, body, _ := a.get(t, "/setups/111122223333/a1", cHybrid); code != http.StatusOK || !strings.Contains(body, "applier-a@example.com") {
		t.Fatalf("hybrid detail a1 missing applier-a: code=%d", code)
	}
	for _, path := range []string{"/setups/444455556666/b1", "/api/setups/444455556666/b1", "/api/dashboard", "/setups?format=csv"} {
		code, body, _ := a.get(t, path, cHybrid)
		if code != http.StatusOK {
			t.Fatalf("hybrid %s: code=%d", path, code)
		}
		if strings.Contains(body, "applier-b@example.com") {
			t.Errorf("hybrid %s leaked applier-b for non-group setup b1", path)
		}
	}
}

func TestSetupConfigPanelBaselineOverridesAndYAMLGating(t *testing.T) {
	snap := snapshot()
	// a1 has baseline_models, a custom-limit user, and a config YAML snapshot.
	snap.Reports[0].BaselineModels = []string{
		"global.anthropic.claude-sonnet-4-5-20250929-v1:0",
		"us.amazon.nova-pro-v1:0",
	}
	snap.Reports[0].Defaults.LimitUSD = 200
	snap.Reports[0].People[0].LimitUSD = 450 // custom override
	snap.Reports[0].People[0].PauseAtPercent = 90
	snap.Reports[0].People[0].AlertAtPercent = []int{50, 80}
	if len(snap.Reports[0].People) > 1 {
		snap.Reports[0].People[1].LimitUSD = 200 // matches default
	}
	secretYAML := "id: a1\naccount: \"111122223333\"\n# sentinel-config-snapshot\n"
	snap.Reports[0].Config = &fleet.ConfigSnapshot{
		AppliedAt: now.Add(-time.Hour),
		YAML:      secretYAML,
	}
	// b1 simulates an older report without baseline_models or config snapshot.
	snap.Reports[1].BaselineModels = nil
	snap.Reports[1].Config = nil

	a := newApp(t, func(s *Server) { s.Data = &fakeData{snap: snap} })

	// 1. Global admin on a1: sees collapsible Baseline (2), Limit column with $450 custom,
	// Fields/YAML toggle, read-only label, Copy button, and YAML content in HTML + JSON.
	cGlobal := signIn(t, "idp-admins")
	code, body, _ := a.get(t, "/setups/111122223333/a1", cGlobal)
	if code != http.StatusOK {
		t.Fatalf("global a1 detail: %d", code)
	}
	for _, want := range []string{
		`<details class="baseline-models"><summary>Baseline (2)</summary>`,
		`global.anthropic.claude-sonnet-4-5-20250929-v1:0`,
		`<th class="num sortable">Limit</th>`,
		`$450 <span class="tag">custom</span>`,
		`data-cfg-mode`,
		`as last applied (read-only)`,
		`data-copy="config-yaml-code"`,
		`sentinel-config-snapshot`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("global a1 HTML missing %q", want)
		}
	}
	code, apiBody, _ := a.get(t, "/api/setups/111122223333/a1", cGlobal)
	if code != http.StatusOK || !strings.Contains(apiBody, `"config_yaml"`) || !strings.Contains(apiBody, "sentinel-config-snapshot") {
		t.Fatalf("global /api/setups a1 missing config_yaml: code=%d body=%s", code, apiBody)
	}

	// 2. Older report (b1): shows "Baseline: not reported" and no YAML toggle.
	code, b1Body, _ := a.get(t, "/setups/444455556666/b1", cGlobal)
	if code != http.StatusOK || !strings.Contains(b1Body, "Baseline: not reported") || strings.Contains(b1Body, "data-cfg-mode") {
		t.Fatalf("older report b1 rendering wrong: code=%d", code)
	}

	// 3. Group admin on a1: sees Baseline and custom Limit, but Config YAML is stripped server-side
	// from HTML, /api/setups, /api/dashboard, and /setups?format=json.
	cGroup := signIn(t, "idp-team-a")
	for _, path := range []string{"/setups/111122223333/a1", "/api/setups/111122223333/a1", "/api/dashboard", "/setups?format=json"} {
		code, resp, _ := a.get(t, path, cGroup)
		if code != http.StatusOK {
			t.Fatalf("group %s: code=%d", path, code)
		}
		for _, leak := range []string{"sentinel-config-snapshot", "config_yaml", "data-cfg-mode", "as last applied (read-only)"} {
			if strings.Contains(resp, leak) {
				t.Errorf("group admin %s leaked %q", path, leak)
			}
		}
	}

	// 4. Account admin & Bedrock user: never see Config YAML.
	snap.Reports[1].Config = &fleet.ConfigSnapshot{AppliedAt: now, YAML: "id: b1\n# b1-secret-yaml\n"}
	cAcct := signIn(t, "idp-acct-b")
	for _, path := range []string{"/setups/444455556666/b1", "/api/setups/444455556666/b1", "/setups?format=json"} {
		code, resp, _ := a.get(t, path, cAcct)
		if code != http.StatusOK {
			t.Fatalf("account %s: code=%d", path, code)
		}
		for _, leak := range []string{"b1-secret-yaml", "config_yaml", "data-cfg-mode"} {
			if strings.Contains(resp, leak) {
				t.Errorf("account admin %s leaked %q", path, leak)
			}
		}
	}
	cUser := signIn(t, "bedrock-user-b1-carol")
	if code, resp, _ := a.get(t, "/me", cUser); code != http.StatusOK || strings.Contains(resp, "b1-secret-yaml") {
		t.Fatalf("user /me leaked config snapshot: code=%d", code)
	}
}
