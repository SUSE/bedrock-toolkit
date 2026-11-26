package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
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

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
)

// idp is a fake OpenID provider. /authorize signs in user at once and redirects back with a code.
type idp struct {
	srv    *httptest.Server
	key    *rsa.PrivateKey
	mu     sync.Mutex
	codes  map[string]url.Values // code -> the authorize request
	claims map[string]any
	// badNonce makes the ID token carry another nonce.
	badNonce bool
	// giveRefresh makes the IdP issue refresh tokens, which it rotates on each use.
	giveRefresh bool
	refresh     map[string]bool
	// down makes the token endpoint fail with a 503.
	down bool
	// refreshes counts the refresh grants.
	refreshes int
	// methods are the token endpoint's client authentication methods it announces.
	methods []string
	// refuseCode makes the code grant fail; tokenCalls records each token request's client
	// authentication ("basic" or "post") and grant type.
	refuseCode bool
	tokenCalls []string
	// endSession makes the IdP announce an end_session_endpoint.
	endSession bool
}

func newIdP(t *testing.T) *idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{key: key, codes: map[string]url.Values{}, refresh: map[string]bool{}}
	mux := http.NewServeMux()
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	iss := p.srv.URL
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		d := map[string]any{"issuer": iss, "authorization_endpoint": iss + "/authorize",
			"token_endpoint": iss + "/token", "jwks_uri": iss + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"}}
		if p.methods != nil {
			d["token_endpoint_auth_methods_supported"] = p.methods
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.endSession {
			d["end_session_endpoint"] = iss + "/logout?realm=r"
		}
		_ = json.NewEncoder(w).Encode(d)
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		code := random()
		p.mu.Lock()
		p.codes[code] = q
		p.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		p.mu.Lock()
		defer p.mu.Unlock()
		how := "post"
		if _, _, ok := r.BasicAuth(); ok {
			how = "basic"
		}
		p.tokenCalls = append(p.tokenCalls, how+" "+r.PostForm.Get("grant_type"))
		invalid := func() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		}
		cl := map[string]any{"iss": iss, "aud": r.PostForm.Get("client_id"), "sub": "u-1",
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
		if r.PostForm.Get("grant_type") == "refresh_token" {
			p.refreshes++
			if p.down {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if !p.refresh[r.PostForm.Get("refresh_token")] {
				invalid()
				return
			}
			delete(p.refresh, r.PostForm.Get("refresh_token"))
		} else {
			q, ok := p.codes[r.PostForm.Get("code")]
			delete(p.codes, r.PostForm.Get("code"))
			if p.refuseCode {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"not_allowed"}`))
				return
			}
			sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			if !ok || q.Get("code_challenge_method") != "S256" || base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
				invalid()
				return
			}
			cl["aud"], cl["nonce"] = q.Get("client_id"), q.Get("nonce")
			if p.badNonce {
				cl["nonce"] = "other"
			}
		}
		if cl["aud"] == "" {
			cl["aud"] = "fleet"
		}
		for k, v := range p.claims {
			cl[k] = v
		}
		sig, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
		raw, _ := jwt.Signed(sig).Claims(cl).Serialize()
		resp := map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": raw, "expires_in": 3600}
		if p.giveRefresh {
			rt := random()
			p.refresh[rt] = true
			resp["refresh_token"] = rt
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	return p
}

type app struct {
	a      *Auth
	srv    *httptest.Server
	mu     sync.Mutex
	events []store.AuditEvent
}

func (ap *app) audit() []store.AuditEvent {
	ap.mu.Lock()
	defer ap.mu.Unlock()
	return slices.Clone(ap.events)
}

// newApp serves the auth routes and "/" (which shows the principal) on a loopback http URL.
func newApp(t *testing.T, cfg Config) *app {
	t.Helper()
	ap := &app{}
	mux := http.NewServeMux()
	ap.srv = httptest.NewServer(mux)
	t.Cleanup(ap.srv.Close)
	cfg.BaseURL = ap.srv.URL
	cfg.SessionSecret = []byte(strings.Repeat("s", 32))
	cfg.Authorize = func(groups []string) ([]string, string) {
		var rel []string
		for _, g := range groups {
			if strings.HasPrefix(g, "fleet-") {
				rel = append(rel, g)
			}
		}
		if len(rel) == 0 {
			return nil, ""
		}
		return rel, "group:" + strings.Join(rel, ",")
	}
	cfg.Audit = func(_ context.Context, e store.AuditEvent) {
		ap.mu.Lock()
		defer ap.mu.Unlock()
		ap.events = append(ap.events, e)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ap.a = a
	a.Routes(mux)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		p, err := a.Session(w, r)
		switch {
		case errors.Is(err, ErrNoAccess):
			w.WriteHeader(http.StatusForbidden)
			return
		case err != nil:
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			return
		}
		_ = json.NewEncoder(w).Encode(p)
	})
	return ap
}

func client(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func me(t *testing.T, c *http.Client, u string) (*Principal, *http.Response) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, resp
	}
	var p Principal
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		t.Fatal(err)
	}
	return &p, resp
}

func TestOIDCSignInAndOut(t *testing.T) {
	p := newIdP(t)
	p.claims = map[string]any{"email": "achen@example.com", "groups": []string{"Everyone", "fleet-eng"}}
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet", ClientSecret: "secret"})
	c := client(t)

	who, resp := me(t, c, ap.srv.URL+"/reports?by=user")
	if who == nil {
		t.Fatalf("sign-in failed: %s", resp.Status)
	}
	if who.Email != "achen@example.com" || !slices.Equal(who.Groups, []string{"fleet-eng"}) || who.CSRF == "" {
		t.Fatalf("principal %+v", who)
	}
	if resp.Request.URL.Path != "/reports" || resp.Request.URL.RawQuery != "by=user" {
		t.Fatalf("landed on %s", resp.Request.URL)
	}
	if ev := ap.audit(); len(ev) != 1 || ev[0].Event != "sign-in" || ev[0].Roles != "group:fleet-eng" || ev[0].IP == "" || ev[0].Remote == "" {
		t.Fatalf("audit %+v", ev)
	}

	// Sign-out needs the session's CSRF token and the app's origin.
	post := func(token, origin string) int {
		req, _ := http.NewRequest(http.MethodPost, ap.srv.URL+"/logout", strings.NewReader(url.Values{"csrf": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		noFollow := *c
		noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := noFollow.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("wrong", ap.srv.URL); code != http.StatusForbidden {
		t.Fatalf("bad token: %d", code)
	}
	if code := post(who.CSRF, "https://evil.example.com"); code != http.StatusForbidden {
		t.Fatalf("bad origin: %d", code)
	}
	if code := post(who.CSRF, ap.srv.URL); code != http.StatusSeeOther {
		t.Fatalf("logout: %d", code)
	}
	if ev := ap.audit(); len(ev) != 2 || ev[1].Event != "sign-out" {
		t.Fatalf("audit %+v", ev)
	}
	// Signed out: back to the IdP (which signs in again at once in this fake).
	noFollow := *c
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, _ = noFollow.Get(ap.srv.URL + "/")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
		t.Fatalf("after logout: %s %s", resp.Status, resp.Header.Get("Location"))
	}
}

func TestOIDCClientAuthStyle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		methods []string
		secret  string
		refuse  bool
		want    []string
	}{
		{name: "default basic", secret: "s", want: []string{"basic authorization_code"}},
		{name: "post only", methods: []string{"client_secret_post", "private_key_jwt"}, secret: "s", want: []string{"post authorization_code"}},
		{name: "both", methods: []string{"client_secret_post", "client_secret_basic"}, secret: "s", want: []string{"basic authorization_code"}},
		{name: "public client", want: []string{"post authorization_code"}},
		// A refused code isn't sent again the other way: the IdP's own error is what the admin sees.
		{name: "refused once", secret: "s", refuse: true, want: []string{"basic authorization_code"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newIdP(t)
			p.methods, p.refuseCode = tc.methods, tc.refuse
			p.claims = map[string]any{"email": "achen@example.com", "groups": []string{"fleet-eng"}}
			ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet", ClientSecret: tc.secret})
			who, resp := me(t, client(t), ap.srv.URL+"/")
			if (who != nil) == tc.refuse {
				t.Fatalf("signed in: %v, %s", who != nil, resp.Status)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if !slices.Equal(p.tokenCalls, tc.want) {
				t.Fatalf("token requests %q, want %q", p.tokenCalls, tc.want)
			}
		})
	}
}

func TestOIDCDenied(t *testing.T) {
	p := newIdP(t)
	p.claims = map[string]any{"email": "achen@example.com", "groups": "Everyone,Staff"}
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet"})
	who, resp := me(t, client(t), ap.srv.URL+"/")
	if who != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("got %+v, %s", who, resp.Status)
	}
	if ev := ap.audit(); len(ev) != 1 || ev[0].Event != "denied" || ev[0].Email != "achen@example.com" || ev[0].IP == "" || ev[0].Remote == "" {
		t.Fatalf("audit %+v", ev)
	}
}

func TestOIDCRejectsBadNonceAndState(t *testing.T) {
	p := newIdP(t)
	p.claims = map[string]any{"groups": []string{"fleet-eng"}}
	p.badNonce = true
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet"})
	if who, resp := me(t, client(t), ap.srv.URL+"/"); who != nil || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("bad nonce: %+v, %s", who, resp.Status)
	}
	// A callback without the browser's login cookie is refused.
	resp, err := http.Get(ap.srv.URL + "/callback?code=x&state=y")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged callback: %s", resp.Status)
	}
}

func TestDevSignIn(t *testing.T) {
	ap := newApp(t, Config{DevGroups: []string{"fleet-admins"}})
	who, resp := me(t, client(t), ap.srv.URL+"/")
	if who == nil || who.Subject != "dev" || !slices.Equal(who.Groups, []string{"fleet-admins"}) {
		t.Fatalf("dev sign-in: %+v, %s", who, resp.Status)
	}
}

func TestNewChecks(t *testing.T) {
	secret := []byte(strings.Repeat("s", 32))
	for _, c := range []struct {
		name string
		cfg  Config
	}{
		{"http off localhost", Config{BaseURL: "http://fleet.example.com", Issuer: "https://idp", ClientID: "c", SessionSecret: secret}},
		{"dev off localhost", Config{BaseURL: "https://fleet.example.com", DevGroups: []string{"g"}, SessionSecret: secret}},
		{"no issuer", Config{BaseURL: "https://fleet.example.com", ClientID: "c", SessionSecret: secret}},
		{"short secret", Config{BaseURL: "https://fleet.example.com", Issuer: "https://idp", ClientID: "c", SessionSecret: []byte("short")}},
		{"IdP logout with dev sign-in", Config{BaseURL: "http://127.0.0.1", DevGroups: []string{"g"}, SessionSecret: secret, IdPLogout: true, LogoutHints: newHints()}},
		{"IdP logout without a store", Config{BaseURL: "https://fleet.example.com", Issuer: "https://idp", ClientID: "c", SessionSecret: secret, IdPLogout: true}},
	} {
		if _, err := New(c.cfg); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
	a, err := New(Config{BaseURL: "https://fleet.example.com", Issuer: "https://idp", ClientID: "c", SessionSecret: secret})
	if err != nil || a.session != "__Host-bedrock-fleet" || !a.secure {
		t.Fatalf("https: %v %+v", err, a)
	}
}

func TestSessionCookieTampering(t *testing.T) {
	a, err := New(Config{BaseURL: "https://fleet.example.com", Issuer: "https://idp", ClientID: "c", SessionSecret: []byte(strings.Repeat("s", 32))})
	if err != nil {
		t.Fatal(err)
	}
	p := Principal{Subject: "u", Expires: time.Now().Add(time.Hour).Unix()}
	good, _ := a.seal(a.session, p)
	expired, _ := a.seal(a.session, Principal{Subject: "u", Expires: time.Now().Add(-time.Second).Unix()})
	asLogin, _ := a.seal(a.login, p)
	flip := []byte(good)
	flip[10] ^= 1
	for name, v := range map[string]string{"good": good, "expired": expired, "login cookie": asLogin, "tampered": string(flip), "junk": "x"} {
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

func noRedirect(c *http.Client) *http.Client {
	n := *c
	n.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &n
}

func TestGroupRefreshWithRefreshToken(t *testing.T) {
	p := newIdP(t)
	p.giveRefresh = true
	p.claims = map[string]any{"email": "achen@example.com", "groups": []string{"fleet-eng"}}
	clk := &clock{t: time.Now()}
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet", GroupRefresh: 15 * time.Minute, Now: clk.Now})
	c := client(t)
	if who, resp := me(t, c, ap.srv.URL+"/"); who == nil || who.Refresh == "" {
		t.Fatalf("sign-in: %+v %s", who, resp.Status)
	}

	// Within the interval: no IdP call.
	clk.Add(10 * time.Minute)
	if who, _ := me(t, noRedirect(c), ap.srv.URL+"/"); who == nil || p.refreshes != 0 {
		t.Fatalf("early refresh: %d", p.refreshes)
	}

	// Added to a group: seen at the next check, without signing in again. Parallel requests use
	// the rotating refresh token once.
	p.mu.Lock()
	p.claims["groups"] = []string{"fleet-eng", "fleet-ops"}
	p.mu.Unlock()
	clk.Add(6 * time.Minute)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if who, resp := me(t, noRedirect(c), ap.srv.URL+"/"); who == nil || !slices.Equal(who.Groups, []string{"fleet-eng", "fleet-ops"}) {
				t.Errorf("after the change: %+v %s", who, resp.Status)
			}
		})
	}
	wg.Wait()
	if p.refreshes != 1 {
		t.Errorf("refreshes: %d", p.refreshes)
	}
	if ev := ap.audit(); len(ev) != 2 || ev[1].Event != "access-changed" || ev[1].Roles != "group:fleet-eng,fleet-ops" {
		t.Errorf("audit %+v", ev)
	}

	// The IdP is down: the session keeps its groups for up to two intervals, then signs in again.
	p.mu.Lock()
	p.down = true
	p.mu.Unlock()
	clk.Add(16 * time.Minute)
	if who, _ := me(t, noRedirect(c), ap.srv.URL+"/"); who == nil {
		t.Fatal("IdP down: session dropped at once")
	}
	clk.Add(15 * time.Minute)
	if who, resp := me(t, noRedirect(c), ap.srv.URL+"/x"); who != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("IdP down too long: %+v", who)
	}
}

func TestGroupRefreshRemovesAccess(t *testing.T) {
	p := newIdP(t)
	p.giveRefresh = true
	p.claims = map[string]any{"email": "achen@example.com", "groups": []string{"fleet-eng"}}
	clk := &clock{t: time.Now()}
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet", Now: clk.Now})
	c := client(t)
	if who, _ := me(t, c, ap.srv.URL+"/"); who == nil {
		t.Fatal("sign-in")
	}
	p.mu.Lock()
	p.claims["groups"] = []string{"Everyone"}
	p.mu.Unlock()
	clk.Add(16 * time.Minute)
	if who, resp := me(t, noRedirect(c), ap.srv.URL+"/"); who != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("removed: %+v %s", who, resp.Status)
	}
	if ev := ap.audit(); len(ev) != 2 || ev[1].Event != "denied" || !strings.Contains(ev[1].Detail, "group check") {
		t.Errorf("audit %+v", ev)
	}
	// The session is gone.
	if _, resp := me(t, noRedirect(c), ap.srv.URL+"/"); resp.StatusCode != http.StatusFound {
		t.Errorf("after removal: %s", resp.Status)
	}
}

func TestGroupRefreshWithoutRefreshToken(t *testing.T) {
	p := newIdP(t)
	p.claims = map[string]any{"email": "achen@example.com", "groups": []string{"fleet-eng"}}
	clk := &clock{t: time.Now()}
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet", Now: clk.Now})
	c := client(t)
	if who, _ := me(t, c, ap.srv.URL+"/"); who == nil || who.Refresh != "" {
		t.Fatal("sign-in")
	}
	clk.Add(16 * time.Minute)
	resp, err := noRedirect(c).Get(ap.srv.URL + "/x?y=1")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/login?next=%2Fx%3Fy%3D1" {
		t.Fatalf("got %s %s", resp.Status, resp.Header.Get("Location"))
	}
	// Signing in again (silent at the IdP) starts a fresh check.
	if who, _ := me(t, c, ap.srv.URL+"/"); who == nil || who.Checked != clk.Now().Unix() {
		t.Fatalf("again: %+v", who)
	}
}

func TestSessionDropsTooLargeRefreshToken(t *testing.T) {
	a, err := New(Config{BaseURL: "http://localhost:8080", DevGroups: []string{"g"}, SessionSecret: []byte(strings.Repeat("s", 32)),
		Authorize: func(g []string) ([]string, string) { return g, "x" }})
	if err != nil {
		t.Fatal(err)
	}
	p := &Principal{Subject: "u", Groups: []string{"g"}, Refresh: strings.Repeat("r", 4000)}
	v, err := a.sealSession(p)
	if err != nil || len(v) > maxCookie || p.Refresh != "" {
		t.Fatalf("got %d bytes, %v, refresh %d", len(v), err, len(p.Refresh))
	}
	p.Groups = []string{strings.Repeat("g", 4000)}
	if _, err := a.sealSession(p); err == nil {
		t.Fatal("too many groups: no error")
	}
}

// hints is an in-memory LogoutHints.
type hints struct {
	mu      sync.Mutex
	m       map[string]string
	expires map[string]time.Time
	puts    int
	cleaned int
}

func newHints() *hints { return &hints{m: map[string]string{}, expires: map[string]time.Time{}} }

func (h *hints) PutLogoutHint(_ context.Context, id, hint string, expires time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.m[id], h.expires[id] = hint, expires
	h.puts++
	return nil
}

func (h *hints) TakeLogoutHint(_ context.Context, id string, now time.Time) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, exp := h.m[id], h.expires[id]
	delete(h.m, id)
	if !exp.After(now) {
		return "", nil
	}
	return v, nil
}

func (h *hints) DeleteLogoutHint(_ context.Context, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.m, id)
	return nil
}

func (h *hints) DeleteExpiredLogoutHints(_ context.Context, now time.Time) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cleaned++
	var n int64
	for id, exp := range h.expires {
		if _, ok := h.m[id]; ok && !exp.After(now) {
			delete(h.m, id)
			n++
		}
	}
	return n, nil
}

func (h *hints) only(t *testing.T) string {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.m) != 1 {
		t.Fatalf("hints: %d, want 1", len(h.m))
	}
	for _, v := range h.m {
		return v
	}
	return ""
}

func (h *hints) len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.m)
}

// logout posts Sign out and returns where it sends the browser.
func logout(t *testing.T, ap *app, c *http.Client, csrf string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, ap.srv.URL+"/logout", strings.NewReader(url.Values{"csrf": {csrf}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", ap.srv.URL)
	resp, err := noRedirect(c).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout: %s", resp.Status)
	}
	return resp.Header.Get("Location")
}

func sessionCookie(ap *app, c *http.Client) string {
	u, _ := url.Parse(ap.srv.URL)
	for _, k := range c.Jar.Cookies(u) {
		if k.Name == "bedrock-fleet" {
			return k.Value
		}
	}
	return ""
}

func TestIdPLogout(t *testing.T) {
	p := newIdP(t)
	p.endSession = true
	p.claims = map[string]any{"email": "achen@example.com", "groups": []string{"fleet-eng"}}
	h := newHints()
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet", IdPLogout: true, LogoutHints: h})
	c := client(t)
	who, _ := me(t, c, ap.srv.URL+"/")
	if who == nil {
		t.Fatal("sign-in")
	}
	sealed := h.only(t)
	if strings.Count(sealed, ".") != 0 {
		t.Fatalf("hint stored in the clear: %s", sealed)
	}
	if fa := ap.a.FormActions(); !slices.Equal(fa, []string{p.srv.URL}) {
		t.Fatalf("form actions %v", fa)
	}

	// The session cookie is the same size as without the option: the ID token is not in it.
	plain := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet"})
	c2 := client(t)
	if who, _ := me(t, c2, plain.srv.URL+"/"); who == nil {
		t.Fatal("sign-in without the option")
	}
	if a, b := len(sessionCookie(ap, c)), len(sessionCookie(plain, c2)); a != b {
		t.Fatalf("cookie %d bytes with the option, %d without", a, b)
	}
	if plain.a.FormActions() != nil {
		t.Fatal("form actions without the option")
	}
	if loc := logout(t, plain, c2, mustMe(t, c2, plain).CSRF); loc != "/signed-out" {
		t.Fatalf("without the option: %s", loc)
	}

	loc, err := url.Parse(logout(t, ap, c, who.CSRF))
	if err != nil || loc.Scheme+"://"+loc.Host+loc.Path != p.srv.URL+"/logout" {
		t.Fatalf("logout went to %s", loc)
	}
	q := loc.Query()
	if q.Get("realm") != "r" || q.Get("client_id") != "fleet" || q.Get("post_logout_redirect_uri") != ap.srv.URL+"/signed-out" {
		t.Fatalf("logout query %v", q)
	}
	if strings.Count(q.Get("id_token_hint"), ".") != 2 {
		t.Fatalf("id_token_hint %q", q.Get("id_token_hint"))
	}
	if h.len() != 0 {
		t.Fatal("hint kept after sign-out")
	}
	if sessionCookie(ap, c) != "" {
		t.Fatal("session kept after sign-out")
	}
	if ev := ap.audit(); ev[len(ev)-1].Event != "sign-out" {
		t.Fatalf("audit %+v", ev)
	}
}

func mustMe(t *testing.T, c *http.Client, ap *app) *Principal {
	t.Helper()
	who, resp := me(t, noRedirect(c), ap.srv.URL+"/")
	if who == nil {
		t.Fatalf("not signed in: %s", resp.Status)
	}
	return who
}

func TestIdPLogoutWithoutHintOrEndpoint(t *testing.T) {
	p := newIdP(t)
	p.endSession = true
	p.claims = map[string]any{"groups": []string{"fleet-eng"}}
	h := newHints()
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet", IdPLogout: true, LogoutHints: h})
	c := client(t)
	who, _ := me(t, c, ap.srv.URL+"/")
	if who == nil {
		t.Fatal("sign-in")
	}
	// The hint is gone (say, the database lost it): the IdP is still asked, without the hint.
	_ = h.DeleteLogoutHint(context.Background(), hintID(who))
	loc, _ := url.Parse(logout(t, ap, c, who.CSRF))
	if loc.Path != "/logout" || loc.Query().Has("id_token_hint") || loc.Query().Get("client_id") != "fleet" {
		t.Fatalf("without hint: %s", loc)
	}

	// No end_session_endpoint: the app signs out alone and says so.
	p.mu.Lock()
	p.endSession = false
	p.mu.Unlock()
	ap2 := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet", IdPLogout: true, LogoutHints: h})
	c2 := client(t)
	who2, _ := me(t, c2, ap2.srv.URL+"/")
	if who2 == nil {
		t.Fatal("sign-in 2")
	}
	if loc := logout(t, ap2, c2, who2.CSRF); loc != "/signed-out?idp=unavailable" {
		t.Fatalf("no endpoint: %s", loc)
	}
	if h.len() != 0 {
		t.Fatal("hint kept after sign-out without an endpoint")
	}
}

func TestIdPLogoutHintFollowsTheSession(t *testing.T) {
	p := newIdP(t)
	p.endSession = true
	p.giveRefresh = true
	p.claims = map[string]any{"groups": []string{"fleet-eng"}}
	h := newHints()
	clk := &clock{t: time.Now()}
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet", IdPLogout: true, LogoutHints: h, Now: clk.Now})
	c := client(t)
	if who, _ := me(t, c, ap.srv.URL+"/"); who == nil {
		t.Fatal("sign-in")
	}
	first := h.only(t)

	// A group check brings a new ID token: it replaces the hint.
	clk.Add(16 * time.Minute)
	mustMe(t, c, ap)
	if h.puts != 2 || h.only(t) == first {
		t.Fatalf("hint not renewed: %d puts", h.puts)
	}

	// Access removed: the session and its hint go.
	p.mu.Lock()
	p.claims["groups"] = []string{"Everyone"}
	p.mu.Unlock()
	clk.Add(16 * time.Minute)
	if _, resp := me(t, noRedirect(c), ap.srv.URL+"/"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("after removal: %s", resp.Status)
	}
	if h.len() != 0 {
		t.Fatal("hint kept after the session ended")
	}

	// Expired sessions' hints are deleted by the cleanup.
	_ = h.PutLogoutHint(context.Background(), "old", "x", clk.Now().Add(-time.Second))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ap.a.Run(ctx)
	if h.len() != 0 || h.cleaned != 1 {
		t.Fatalf("cleanup: %d left, %d runs", h.len(), h.cleaned)
	}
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
