package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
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
}

func newIdP(t *testing.T) *idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{key: key, codes: map[string]url.Values{}}
	mux := http.NewServeMux()
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	iss := p.srv.URL
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": iss, "authorization_endpoint": iss + "/authorize",
			"token_endpoint": iss + "/token", "jwks_uri": iss + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"}})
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
		q, ok := p.codes[r.PostForm.Get("code")]
		delete(p.codes, r.PostForm.Get("code"))
		p.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || q.Get("code_challenge_method") != "S256" || base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		nonce := q.Get("nonce")
		if p.badNonce {
			nonce = "other"
		}
		cl := map[string]any{"iss": iss, "aud": q.Get("client_id"), "sub": "u-1", "nonce": nonce,
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
		for k, v := range p.claims {
			cl[k] = v
		}
		sig, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
		raw, _ := jwt.Signed(sig).Claims(cl).Serialize()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": raw, "expires_in": 3600})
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
		p, ok := a.Principal(r)
		if !ok {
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
	if ev := ap.audit(); len(ev) != 1 || ev[0].Event != "sign-in" || ev[0].Roles != "group:fleet-eng" {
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

func TestOIDCDenied(t *testing.T) {
	p := newIdP(t)
	p.claims = map[string]any{"email": "achen@example.com", "groups": "Everyone,Staff"}
	ap := newApp(t, Config{Issuer: p.srv.URL, ClientID: "fleet"})
	who, resp := me(t, client(t), ap.srv.URL+"/")
	if who != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("got %+v, %s", who, resp.Status)
	}
	if ev := ap.audit(); len(ev) != 1 || ev[0].Event != "denied" || ev[0].Email != "achen@example.com" {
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
