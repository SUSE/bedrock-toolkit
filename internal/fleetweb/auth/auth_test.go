package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

const (
	acct     = "111122223333"
	adminARN = "arn:aws:sts::" + acct + ":assumed-role/AWSReservedSSO_Admin_abc/achen@example.com"
	userARN  = "arn:aws:sts::" + acct + ":assumed-role/bedrock-user-dev-bsmith/bsmith@example.com"
)

// keys are the fake STS's credentials: access key ID -> secret and the ARN it signs in as.
var keys = map[string]struct{ secret, arn string }{
	"AKIDADMIN": {"admin-secret", adminARN},
	"AKIDUSER":  {"user-secret", userARN},
}

// fakeSTS checks each request's SigV4 signature, as STS does, and answers GetCallerIdentity.
type fakeSTS struct {
	srv   *httptest.Server
	mu    sync.Mutex
	calls int
	down  bool
}

func newSTS(t *testing.T) *fakeSTS {
	t.Helper()
	f := &fakeSTS{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls++
		down := f.down
		f.mu.Unlock()
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		scope, signed, err := parseAuthorization(r.Header.Get("Authorization"))
		k, ok := keys[scope[0]]
		if err != nil || !ok {
			stsDeny(w, "InvalidClientTokenId", "unknown key")
			return
		}
		// Sign the request again with only its signed headers; the signatures must match.
		re, _ := http.NewRequest(http.MethodPost, "https://"+r.Host+"/", strings.NewReader(string(body)))
		for _, h := range signed {
			if h != "host" && h != "content-length" {
				re.Header[http.CanonicalHeaderKey(h)] = r.Header.Values(h)
			}
		}
		at, _ := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
		sum := sha256.Sum256(body)
		_ = v4.NewSigner().SignHTTP(context.Background(), aws.Credentials{AccessKeyID: scope[0], SecretAccessKey: k.secret},
			re, hex.EncodeToString(sum[:]), "sts", scope[2], at)
		if re.Header.Get("Authorization") != r.Header.Get("Authorization") {
			stsDeny(w, "SignatureDoesNotMatch", "bad signature")
			return
		}
		c, _ := fleet.ParseCaller(k.arn)
		_, _ = fmt.Fprintf(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>%s</Arn><UserId>AROA:%s</UserId><Account>%s</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`,
			k.arn, c.Session, c.Account)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func stsDeny(w http.ResponseWriter, code, msg string) {
	w.WriteHeader(http.StatusForbidden)
	_, _ = fmt.Fprintf(w, `<ErrorResponse><Error><Code>%s</Code><Message>%s</Message></Error></ErrorResponse>`, code, msg)
}

type app struct {
	a     *Auth
	srv   *httptest.Server
	sts   *fakeSTS
	clock *clock
	mu    sync.Mutex
	evs   []store.AuditEvent
}

func (ap *app) audit() []store.AuditEvent {
	ap.mu.Lock()
	defer ap.mu.Unlock()
	return slices.Clone(ap.evs)
}

// newApp serves the auth routes and "/" (which shows the principal) on a loopback http URL, with
// AWS sign-in through a fake STS, or the dev sign-in when dev is set.
func newApp(t *testing.T, dev string) *app {
	t.Helper()
	ap := &app{clock: &clock{t: time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)}}
	mux := http.NewServeMux()
	ap.srv = httptest.NewServer(mux)
	t.Cleanup(ap.srv.Close)
	st, err := store.Open("sqlite::memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	ap.sts = newSTS(t)
	cfg := Config{
		BaseURL:       ap.srv.URL,
		SessionSecret: []byte(strings.Repeat("s", 32)),
		DevRole:       dev,
		Tickets:       st,
		Now:           ap.clock.Now,
		Log:           slog.New(slog.DiscardHandler),
		Authorize: func(c fleet.Caller, _ weblogin.View) (string, string) {
			if c.Name == "AWSReservedSSO_Admin_abc" {
				return "global", ""
			}
			return "", ""
		},
		Audit: func(_ context.Context, e store.AuditEvent) {
			ap.mu.Lock()
			defer ap.mu.Unlock()
			ap.evs = append(ap.evs, e)
		},
	}
	if dev == "" {
		cfg.STS = &Verifier{Endpoint: ap.sts.srv.URL, Nonces: st, Now: ap.clock.Now}
	}
	if ap.a, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	ap.a.Routes(mux)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		p, err := ap.a.Session(w, r)
		if err != nil {
			http.Error(w, "sign in", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(p)
	})
	return ap
}

// sign makes a sign-in request with key, for server, at the app's clock.
func (ap *app) sign(t *testing.T, key, region, server, nonce string) weblogin.LoginRequest {
	t.Helper()
	req, err := weblogin.Sign(context.Background(), aws.Credentials{AccessKeyID: key, SecretAccessKey: keys[key].secret},
		region, server, nonce, ap.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// post sends a sign-in request and returns the status and the answer (or the error message).
func (ap *app) post(t *testing.T, req weblogin.LoginRequest) (int, weblogin.LoginResponse, string) {
	t.Helper()
	b, _ := json.Marshal(req)
	resp, err := http.Post(ap.srv.URL+weblogin.Path, "application/json", strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out weblogin.LoginResponse
	var e struct {
		Error string `json:"error"`
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &out)
	_ = json.Unmarshal(raw, &e)
	return resp.StatusCode, out, e.Error
}

func client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func me(t *testing.T, c *http.Client, u string) *Principal {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var p Principal
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		t.Fatal(err)
	}
	return &p
}

const nonce = "0123456789abcdef0123"

func TestAWSSignInAndOut(t *testing.T) {
	ap := newApp(t, "")
	code, res, msg := ap.post(t, ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, nonce))
	if code != 200 || res.ARN != adminARN || res.Roles != "global" || !strings.HasPrefix(res.URL, ap.srv.URL+"/login/aws?code=") {
		t.Fatalf("sign-in request: %d %+v %s", code, res, msg)
	}
	c := client()
	if p := me(t, c, res.URL); p == nil || p.ARN != adminARN || p.CSRF == "" || p.Caller().Name != "AWSReservedSSO_Admin_abc" {
		t.Fatalf("code: %+v", p)
	}
	// The code is single use: a second browser can't take the same session.
	if p := me(t, client(), res.URL); p != nil {
		t.Fatal("code reused")
	}
	if r, err := client().Get(res.URL); err != nil {
		t.Fatal(err)
	} else {
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), "<h1>Sign-in link expired</h1>") {
			t.Errorf("reused code: %d\n%s", r.StatusCode, b)
		}
	}
	p := me(t, c, ap.srv.URL+"/")
	if p == nil {
		t.Fatal("no session")
	}
	// Sign-out needs the session's CSRF token: one from an older session (another tab) asks again,
	// with this session's token, and signs out nobody.
	resp, _ := c.PostForm(ap.srv.URL+"/logout", url.Values{"csrf": {"wrong"}})
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != "/logout" || !strings.Contains(string(b), `<h1>Sign out?</h1>`) ||
		!strings.Contains(string(b), `name="csrf" value="`+p.CSRF+`"`) || me(t, c, ap.srv.URL+"/") == nil {
		t.Fatalf("logout with a stale token: %s %s\n%s", resp.Status, resp.Request.URL, b)
	}
	resp, _ = c.PostForm(ap.srv.URL+"/logout", url.Values{"csrf": {p.CSRF}})
	if resp.Request.URL.Path != "/signed-out" || me(t, c, ap.srv.URL+"/") != nil {
		t.Fatalf("logout: %s %s", resp.Status, resp.Request.URL)
	}
	evs := ap.audit()
	if len(evs) != 2 || evs[0].Event != "sign-in" || evs[1].Event != "sign-out" || evs[0].Roles != "global" ||
		evs[0].Subject != "arn:aws:iam::"+acct+":role/AWSReservedSSO_Admin_abc" || evs[0].Email != "achen@example.com" {
		t.Fatalf("audit: %+v", evs)
	}
}

func TestAWSSignInWithoutAccess(t *testing.T) {
	ap := newApp(t, "")
	code, res, _ := ap.post(t, ap.sign(t, "AKIDUSER", "", ap.srv.URL, nonce))
	if code != 200 || res.Roles != "" {
		t.Fatalf("%d %+v", code, res)
	}
	// A person without admin access still gets a session: the app shows them their own usage or
	// how to get access.
	if p := me(t, client(), res.URL); p == nil || p.ARN != userARN {
		t.Fatalf("session: %+v", p)
	}
	if evs := ap.audit(); len(evs) != 1 || evs[0].Event != "denied" || evs[0].Roles != "none" {
		t.Fatalf("audit: %+v", evs)
	}
}

func TestAWSSignInRefusals(t *testing.T) {
	ap := newApp(t, "")
	good := func() weblogin.LoginRequest {
		return ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, weblogin.Nonce())
	}
	for name, c := range map[string]struct {
		req  func() weblogin.LoginRequest
		code int
		msg  string
	}{
		"another app": {func() weblogin.LoginRequest {
			return ap.sign(t, "AKIDADMIN", "us-west-2", "https://other.example.com", weblogin.Nonce())
		}, 400, "not this app"},
		"not STS": {func() weblogin.LoginRequest {
			r := good()
			r.URL = "https://sts.evil.example.com/"
			r.Headers["Host"] = []string{"sts.evil.example.com"}
			return r
		}, 400, "not an allowed STS endpoint"},
		"unlisted region": {func() weblogin.LoginRequest {
			return ap.sign(t, "AKIDADMIN", "xx-moon-1", ap.srv.URL, weblogin.Nonce())
		}, 400, "not an allowed STS endpoint"},
		"http": {func() weblogin.LoginRequest { r := good(); r.URL = "http://sts.us-west-2.amazonaws.com/"; return r }, 400, "https://sts"},
		"host differs": {func() weblogin.LoginRequest {
			r := good()
			r.Headers["Host"] = []string{"sts.us-east-1.amazonaws.com"}
			return r
		}, 400, "Host header"},
		"another action": {func() weblogin.LoginRequest {
			r := good()
			r.Body = "Action=AssumeRole&Version=2011-06-15"
			return r
		}, 400, "GetCallerIdentity"},
		"nonce unsigned": {func() weblogin.LoginRequest {
			r := good()
			a := r.Headers["Authorization"][0]
			r.Headers["Authorization"] = []string{strings.Replace(a, ";x-bedrock-fleet-nonce", "", 1)}
			return r
		}, 400, "cover x-bedrock-fleet-nonce"},
		"short nonce": {func() weblogin.LoginRequest { return ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, "short") }, 400, "16 to 128"},
		"tampered signature": {func() weblogin.LoginRequest {
			r := good()
			r.Headers[weblogin.NonceHeader] = []string{weblogin.Nonce()}
			return r
		}, 401, "SignatureDoesNotMatch"},
		"unknown key": {func() weblogin.LoginRequest {
			return ap.sign(t, "AKIDNOBODY", "us-west-2", ap.srv.URL, weblogin.Nonce())
		}, 401, "InvalidClientTokenId"},
	} {
		code, res, msg := ap.post(t, c.req())
		if code != c.code || !strings.Contains(msg, c.msg) || res.URL != "" {
			t.Errorf("%s: %d %q, want %d %q", name, code, msg, c.code, c.msg)
		}
	}
	if evs := ap.audit(); len(evs) != 0 {
		t.Errorf("refused requests are audited: %+v", evs)
	}
}

func TestAWSSignInReplayAndExpiry(t *testing.T) {
	ap := newApp(t, "")
	req := ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, nonce)
	if code, _, msg := ap.post(t, req); code != 200 {
		t.Fatalf("first: %d %s", code, msg)
	}
	if code, _, msg := ap.post(t, req); code != 401 || !strings.Contains(msg, "used already") {
		t.Fatalf("replayed nonce: %d %s", code, msg)
	}
	old := ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, weblogin.Nonce())
	ap.clock.Add(6 * time.Minute)
	if code, _, msg := ap.post(t, old); code != 401 || !strings.Contains(msg, "more than") {
		t.Fatalf("old request: %d %s", code, msg)
	}
	future := ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, weblogin.Nonce())
	ap.clock.Add(-6 * time.Minute)
	if code, _, msg := ap.post(t, future); code != 401 {
		t.Fatalf("future request: %d %s", code, msg)
	}
	// The code lasts CodeTTL.
	_, res, _ := ap.post(t, ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, weblogin.Nonce()))
	ap.clock.Add(CodeTTL + time.Second)
	if p := me(t, client(), res.URL); p != nil {
		t.Fatal("expired code signed in")
	}
	if p := me(t, client(), ap.srv.URL+"/login/aws?code=made-up"); p != nil {
		t.Fatal("made-up code signed in")
	}
}

func TestAWSSignInSTSDown(t *testing.T) {
	ap := newApp(t, "")
	ap.sts.mu.Lock()
	ap.sts.down = true
	ap.sts.mu.Unlock()
	if code, _, msg := ap.post(t, ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, nonce)); code != 502 || !strings.Contains(msg, "can't be reached") {
		t.Fatalf("%d %s", code, msg)
	}
}

func TestSessionExpires(t *testing.T) {
	ap := newApp(t, "")
	_, res, _ := ap.post(t, ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, nonce))
	c := client()
	if me(t, c, res.URL) == nil {
		t.Fatal("no session")
	}
	ap.clock.Add(8*time.Hour + time.Second)
	if me(t, c, ap.srv.URL+"/") != nil {
		t.Fatal("session outlived its TTL")
	}
}

func TestDevSignIn(t *testing.T) {
	ap := newApp(t, "arn:aws:iam::"+acct+":role/team/AWSReservedSSO_Admin_abc")
	c := client()
	resp, err := noRedirect(c).Get(ap.srv.URL + "/login?next=%2Fsetups%3Fby%3Duser")
	if err != nil || resp.Header.Get("Location") != "/setups?by=user" {
		t.Fatalf("dev sign-in next: %v %v", err, resp.Header)
	}
	var fresh *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == FreshLoginCookie {
			fresh = ck
		}
	}
	if fresh == nil || fresh.Value != "1" || fresh.HttpOnly || fresh.MaxAge <= 0 {
		t.Fatalf("expected non-HttpOnly fresh-login marker cookie on sign-in, got %+v", fresh)
	}
	p := me(t, c, ap.srv.URL+"/")
	if p == nil || p.ARN != "arn:aws:sts::"+acct+":assumed-role/AWSReservedSSO_Admin_abc/dev@localhost" {
		t.Fatalf("dev sign-in: %+v", p)
	}
	if code, _, _ := ap.post(t, ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, nonce)); code != 404 {
		t.Fatalf("AWS sign-in with the dev sign-in: %d", code)
	}
}

func TestNewChecks(t *testing.T) {
	secret := []byte(strings.Repeat("s", 32))
	st := &store.Store{}
	v := &Verifier{}
	for _, c := range []struct {
		name string
		cfg  Config
	}{
		{"http off localhost", Config{BaseURL: "http://fleet.example.com", STS: v, Tickets: st, SessionSecret: secret}},
		{"path in base URL", Config{BaseURL: "https://fleet.example.com/app", STS: v, Tickets: st, SessionSecret: secret}},
		{"dev off localhost", Config{BaseURL: "https://fleet.example.com", DevRole: "arn:aws:iam::" + acct + ":role/r", SessionSecret: secret}},
		{"dev glob", Config{BaseURL: "http://localhost:8088", DevRole: "arn:aws:iam::" + acct + ":role/r*", SessionSecret: secret}},
		{"no verifier", Config{BaseURL: "https://fleet.example.com", Tickets: st, SessionSecret: secret}},
		{"no store", Config{BaseURL: "https://fleet.example.com", STS: v, SessionSecret: secret}},
		{"short secret", Config{BaseURL: "https://fleet.example.com", STS: v, Tickets: st, SessionSecret: []byte("short")}},
	} {
		if _, err := New(c.cfg); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
	a, err := New(Config{BaseURL: "https://fleet.example.com", STS: v, Tickets: st, SessionSecret: secret})
	if err != nil || a.session != "__Host-bedrock-fleet" || !a.secure || a.Origin() != "https://fleet.example.com" {
		t.Fatalf("https: %v %+v", err, a)
	}
	// Two local apps on one host have a cookie each: cookies ignore the port.
	for base, want := range map[string]string{"http://127.0.0.1:8088": "bedrock-fleet-8088", "http://127.0.0.1:8090": "bedrock-fleet-8090", "http://localhost": "bedrock-fleet"} {
		if a, err := New(Config{BaseURL: base, STS: v, Tickets: st, SessionSecret: secret}); err != nil || a.session != want {
			t.Errorf("%s: %v %+v", base, err, a)
		}
	}
}

func TestAWSSignInViewAndAudit(t *testing.T) {
	ap := newApp(t, "")
	ap.a.cfg.Authorize = func(c fleet.Caller, view weblogin.View) (string, string) {
		if c.Name != "AWSReservedSSO_Admin_abc" {
			return "", ""
		}
		if view.Kind == weblogin.ViewUser {
			return "", "This role is a fleet admin, not a Bedrock user personal role. Run bedrock-fleet web login instead."
		}
		if view.Kind == weblogin.ViewSetup {
			return "account:" + view.Account + "/" + view.ID, ""
		}
		return "global", ""
	}

	// Invalid view returns 400.
	badReq := ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, weblogin.Nonce())
	badReq.View = &weblogin.View{Kind: "bogus"}
	if code, _, _ := ap.post(t, badReq); code != http.StatusBadRequest {
		t.Fatalf("invalid view: got %d, want 400", code)
	}

	// Denied view returns 403 and writes a denied audit event.
	denyReq := ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, weblogin.Nonce())
	denyReq.View = &weblogin.View{Kind: weblogin.ViewUser}
	if code, _, msg := ap.post(t, denyReq); code != http.StatusForbidden || !strings.Contains(msg, "bedrock-fleet web login") {
		t.Fatalf("denied view: code=%d msg=%q", code, msg)
	}

	// Allowed narrowed view is stored in the cookie and recorded in sign-in and sign-out audit events.
	okReq := ap.sign(t, "AKIDADMIN", "us-west-2", ap.srv.URL, weblogin.Nonce())
	okReq.View = &weblogin.View{Kind: weblogin.ViewSetup, Account: "111122223333", ID: "team"}
	code, res, msg := ap.post(t, okReq)
	if code != http.StatusOK {
		t.Fatalf("setup view sign-in: %d %s", code, msg)
	}
	c := client()
	p := me(t, c, res.URL)
	if p == nil || p.View != *okReq.View {
		t.Fatalf("session principal view = %+v, want %+v", p, okReq.View)
	}
	resp, err := noRedirect(c).PostForm(ap.srv.URL+"/logout", url.Values{"csrf": {p.CSRF}})
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout: %v %d", err, resp.StatusCode)
	}

	ap.mu.Lock()
	evs := append([]store.AuditEvent(nil), ap.evs...)
	ap.mu.Unlock()
	if len(evs) != 3 {
		t.Fatalf("audit events = %+v, want 3 (denied, sign-in, sign-out)", evs)
	}
	if evs[0].Event != "denied" || !strings.Contains(evs[0].Detail, "view user:") {
		t.Errorf("denied audit = %+v", evs[0])
	}
	if evs[1].Event != "sign-in" || evs[1].Detail != "view setup:111122223333/team" {
		t.Errorf("sign-in audit = %+v", evs[1])
	}
	if evs[2].Event != "sign-out" || evs[2].Detail != "view setup:111122223333/team" {
		t.Errorf("sign-out audit = %+v", evs[2])
	}
}

func TestSessionCookieTampering(t *testing.T) {
	a, err := New(Config{BaseURL: "https://fleet.example.com", STS: &Verifier{}, Tickets: &store.Store{}, SessionSecret: []byte(strings.Repeat("s", 32))})
	if err != nil {
		t.Fatal(err)
	}
	p := Principal{ARN: adminARN, Expires: time.Now().Add(time.Hour).Unix()}
	good, _ := a.seal(a.session, p)
	expired, _ := a.seal(a.session, Principal{ARN: adminARN, Expires: time.Now().Add(-time.Second).Unix()})
	asCode, _ := a.seal("login-code:x", p)
	flip := []byte(good)
	flip[10] ^= 1
	for name, v := range map[string]string{"good": good, "expired": expired, "code": asCode, "tampered": string(flip), "junk": "x"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: a.session, Value: v})
		if _, ok := a.Principal(r); ok != (name == "good") {
			t.Errorf("%s: ok = %v", name, ok)
		}
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"/reports?by=user": "/reports?by=user",
		"":                 "/",
		"//evil.example":   "/",
		"/\\evil.example":  "/",
		"https://evil":     "/",
		"reports":          "/",
	} {
		if got := SafeNext(in); got != want {
			t.Errorf("SafeNext(%q) = %q", in, got)
		}
	}
}

func noRedirect(c *http.Client) *http.Client {
	n := *c
	n.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &n
}

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("192.0.2.10/32")}
	for name, c := range map[string]struct {
		remote  string
		xff     []string
		trusted []netip.Prefix
		want    string
	}{
		"direct":                     {"198.51.100.4:4444", nil, trusted, "198.51.100.4"},
		"no trusted proxies":         {"10.0.1.5:4444", []string{"203.0.113.7"}, nil, "10.0.1.5"},
		"untrusted peer spoofs":      {"198.51.100.4:4444", []string{"1.1.1.1"}, trusted, "198.51.100.4"},
		"behind the load balancer":   {"10.0.1.5:4444", []string{"203.0.113.7"}, trusted, "203.0.113.7"},
		"client prepends a fake hop": {"10.0.1.5:4444", []string{"1.1.1.1, 203.0.113.7"}, trusted, "203.0.113.7"},
		"two proxies":                {"10.0.1.5:4444", []string{"203.0.113.7, 192.0.2.10"}, trusted, "203.0.113.7"},
		"split headers":              {"10.0.1.5:4444", []string{"1.1.1.1", "203.0.113.7"}, trusted, "203.0.113.7"},
		"malformed hop":              {"10.0.1.5:4444", []string{"203.0.113.7, junk"}, trusted, "10.0.1.5"},
		"all hops trusted":           {"10.0.1.5:4444", []string{"10.0.2.2"}, trusted, "10.0.2.2"},
		"ipv6":                       {"[2001:db8::1]:4444", nil, trusted, "2001:db8::1"},
		"ipv4-mapped proxy":          {"[::ffff:10.0.1.5]:4444", []string{"203.0.113.7"}, trusted, "203.0.113.7"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		ip, raw := ClientIP(r, c.trusted)
		if ip != c.want {
			t.Errorf("%s: ip %q, want %q", name, ip, c.want)
		}
		if !strings.HasPrefix(raw, c.remote) || (len(c.xff) > 0 && !strings.Contains(raw, "forwarded for "+strings.Join(c.xff, ","))) {
			t.Errorf("%s: raw %q", name, raw)
		}
	}
}
