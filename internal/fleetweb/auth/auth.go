// Package auth signs admins in to the fleet web app with OpenID Connect (authorization code with
// PKCE) and keeps them signed in with an encrypted, authenticated session cookie. The session holds
// only the IdP groups that grant access; what they grant is resolved on every request. The groups
// are checked with the IdP again every GroupRefresh: with the refresh token when the IdP gave one,
// else by a new sign-in.
package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
)

// Principal is a signed-in admin.
type Principal struct {
	Subject string   `json:"sub"`
	Email   string   `json:"email,omitempty"`
	Name    string   `json:"name,omitempty"`
	Groups  []string `json:"groups,omitempty"`
	Expires int64    `json:"exp"`
	// CSRF is the session's token for forms.
	CSRF string `json:"csrf"`
	// Checked is when the IdP last confirmed Groups (Unix seconds).
	Checked int64 `json:"chk,omitempty"`
	// Refresh is the IdP's refresh token, if it gave one. The cookie is encrypted.
	Refresh string `json:"rt,omitempty"`
}

// Display is the admin's name for the page.
func (p *Principal) Display() string {
	for _, s := range []string{p.Email, p.Name, p.Subject} {
		if s != "" {
			return s
		}
	}
	return "unknown"
}

// Config configures sign-in.
type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	// Scopes default to openid, email and profile.
	Scopes []string
	// GroupsClaim is the ID token (or user info) claim with the admin's IdP groups (default "groups").
	GroupsClaim string
	// BaseURL is the app's external URL; the redirect URL is BaseURL + "/callback".
	BaseURL       string
	SessionSecret []byte
	// SessionTTL defaults to 8 hours.
	SessionTTL time.Duration
	// GroupRefresh is how often a session's IdP groups are checked again (default 15 minutes).
	GroupRefresh time.Duration
	// DevGroups, when set, replaces the IdP: /login signs in a local developer with these groups.
	// Only for a base URL on localhost.
	DevGroups []string
	// Authorize keeps the IdP groups that grant access and says what they grant ("" for nothing).
	Authorize func(groups []string) (relevant []string, roles string)
	// IdPLogout makes Sign out end the session at the IdP too (OpenID Connect RP-Initiated
	// Logout), with the session's ID token, kept in LogoutHints, as the id_token_hint.
	IdPLogout   bool
	LogoutHints LogoutHints
	// TrustedProxies are the proxies whose X-Forwarded-For the audit log believes.
	TrustedProxies []netip.Prefix
	// Audit records sign-ins, sign-outs and denied sign-ins.
	Audit  func(ctx context.Context, e store.AuditEvent)
	Log    *slog.Logger
	Client *http.Client
	// Now is the clock (default time.Now).
	Now func() time.Time
}

// LogoutHints keeps sessions' sealed ID tokens server-side, so the session cookie doesn't grow.
// The store implements it.
type LogoutHints interface {
	PutLogoutHint(ctx context.Context, id, hint string, expires time.Time) error
	TakeLogoutHint(ctx context.Context, id string, now time.Time) (string, error)
	DeleteLogoutHint(ctx context.Context, id string) error
	DeleteExpiredLogoutHints(ctx context.Context, now time.Time) (int64, error)
}

// Auth handles sign-in and sessions.
type Auth struct {
	cfg     Config
	aead    cipher.AEAD
	secure  bool
	origin  string
	session string
	login   string

	mu       sync.Mutex
	provider *oidc.Provider
	// refreshing are the group checks in flight, by session, so that a page's parallel requests
	// use a (possibly rotating) refresh token once.
	refreshing sync.Map
}

func (a *Auth) now() time.Time { return a.cfg.Now() }

// MinSecret is the shortest session secret accepted.
const MinSecret = 32

// New checks cfg and returns the handler.
func New(cfg Config) (*Auth, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("base URL: want https://host[:port]")
	}
	local := IsLocalHost(u.Hostname())
	if u.Scheme == "http" && !local {
		return nil, errors.New("base URL: use https, or http only on localhost")
	}
	if len(cfg.DevGroups) > 0 && !local {
		return nil, errors.New("dev sign-in is only for a base URL on localhost")
	}
	if len(cfg.DevGroups) == 0 && (cfg.Issuer == "" || cfg.ClientID == "") {
		return nil, errors.New("OIDC issuer and client ID are required")
	}
	if cfg.IdPLogout && len(cfg.DevGroups) > 0 {
		return nil, errors.New("signing out at the IdP needs an IdP, not the dev sign-in")
	}
	if cfg.IdPLogout && cfg.LogoutHints == nil {
		return nil, errors.New("signing out at the IdP needs a store for the ID tokens")
	}
	if len(cfg.SessionSecret) < MinSecret {
		return nil, fmt.Errorf("session secret: at least %d bytes", MinSecret)
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{oidc.ScopeOpenID, "email", "profile"}
	}
	if !slices.Contains(cfg.Scopes, oidc.ScopeOpenID) {
		cfg.Scopes = append([]string{oidc.ScopeOpenID}, cfg.Scopes...)
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 8 * time.Hour
	}
	if cfg.GroupRefresh <= 0 {
		cfg.GroupRefresh = 15 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 15 * time.Second}
	}
	key := sha256.Sum256(cfg.SessionSecret)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	a := &Auth{cfg: cfg, aead: aead, secure: u.Scheme == "https", origin: u.Scheme + "://" + u.Host,
		session: "bedrock-fleet", login: "bedrock-fleet-login"}
	if a.secure {
		a.session, a.login = "__Host-"+a.session, "__Host-"+a.login
	}
	return a, nil
}

// IsLocalHost reports whether host is the loopback.
func IsLocalHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Dev reports whether the dev sign-in replaces the IdP.
func (a *Auth) Dev() bool { return len(a.cfg.DevGroups) > 0 }

// IdPLogout reports whether Sign out ends the IdP session too.
func (a *Auth) IdPLogout() bool { return a.cfg.IdPLogout }

// Origin is the app's origin (scheme://host[:port]).
func (a *Auth) Origin() string { return a.origin }

// Routes adds /login, /callback and /logout.
func (a *Auth) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /login", a.handleLogin)
	mux.HandleFunc("GET /callback", a.handleCallback)
	mux.HandleFunc("POST /logout", a.handleLogout)
}

// Principal returns the request's signed-in admin.
func (a *Auth) Principal(r *http.Request) (*Principal, bool) {
	c, err := r.Cookie(a.session)
	if err != nil {
		return nil, false
	}
	var p Principal
	if err := a.open(a.session, c.Value, &p); err != nil || a.now().Unix() >= p.Expires || p.Subject == "" {
		return nil, false
	}
	return &p, true
}

// CheckCSRF checks a state-changing request: its csrf form value must be the session's, and its
// Origin (or Referer) must be the app's.
func (a *Auth) CheckCSRF(r *http.Request, p *Principal) bool {
	if o := r.Header.Get("Origin"); o != "" {
		if o != a.origin {
			return false
		}
	} else if ref := r.Header.Get("Referer"); ref != "" && !strings.HasPrefix(ref, a.origin+"/") {
		return false
	}
	tok := r.PostFormValue("csrf")
	return tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(p.CSRF)) == 1
}

// SafeNext returns next if it's a path on this site, else "/".
func SafeNext(next string) string {
	if next == "" || next[0] != '/' || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n") {
		return "/"
	}
	if u, err := url.Parse(next); err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return next
}

type loginState struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Next     string `json:"next"`
	Expires  int64  `json:"exp"`
}

func (a *Auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	next := SafeNext(r.URL.Query().Get("next"))
	if a.Dev() {
		a.cfg.Log.Warn("dev sign-in: no identity provider; anyone who can reach this address is signed in", "groups", a.cfg.DevGroups)
		a.signIn(w, r, claims{Subject: "dev", Email: "dev@localhost", Name: "Local developer"}, a.cfg.DevGroups, "", "", next)
		return
	}
	p, err := a.oidcProvider(r.Context())
	if err != nil {
		a.cfg.Log.Error("identity provider unavailable", "issuer", a.cfg.Issuer, "error", err)
		Error(w, http.StatusServiceUnavailable, "The identity provider can't be reached. Try again in a minute.")
		return
	}
	ls := loginState{State: random(), Nonce: random(), Verifier: oauth2.GenerateVerifier(), Next: next,
		Expires: a.now().Add(10 * time.Minute).Unix()}
	v, err := a.seal(a.login, ls)
	if err != nil {
		Error(w, http.StatusInternalServerError, "Can't start the sign-in.")
		return
	}
	a.setCookie(w, a.login, v, 600)
	http.Redirect(w, r, a.oauth(p).AuthCodeURL(ls.State, oidc.Nonce(ls.Nonce), oauth2.S256ChallengeOption(ls.Verifier)), http.StatusFound)
}

type claims struct {
	Subject string `json:"sub"`
	Email   string `json:"email"`
	Name    string `json:"name"`
}

func (a *Auth) handleCallback(w http.ResponseWriter, r *http.Request) {
	ctx := oidc.ClientContext(r.Context(), a.cfg.Client)
	c, err := r.Cookie(a.login)
	var ls loginState
	if err != nil || a.open(a.login, c.Value, &ls) != nil || a.now().Unix() >= ls.Expires {
		Error(w, http.StatusBadRequest, "The sign-in expired or was started in another browser. Sign in again.")
		return
	}
	a.setCookie(w, a.login, "", -1)
	q := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(ls.State)) != 1 {
		Error(w, http.StatusBadRequest, "The sign-in doesn't match this browser. Sign in again.")
		return
	}
	if e := q.Get("error"); e != "" {
		a.cfg.Log.Warn("identity provider refused the sign-in", "error", e, "description", q.Get("error_description"))
		Error(w, http.StatusForbidden, "The identity provider refused the sign-in: "+e)
		return
	}
	p, err := a.oidcProvider(ctx)
	if err != nil {
		Error(w, http.StatusServiceUnavailable, "The identity provider can't be reached. Try again in a minute.")
		return
	}
	oc := a.oauth(p)
	tok, err := oc.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(ls.Verifier))
	if err != nil {
		a.cfg.Log.Warn("sign-in: code exchange failed", "error", err)
		Error(w, http.StatusBadGateway, "The sign-in couldn't be completed. Sign in again.")
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := p.Verifier(&oidc.Config{ClientID: a.cfg.ClientID}).Verify(ctx, raw)
	if err != nil || subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(ls.Nonce)) != 1 {
		a.cfg.Log.Warn("sign-in: invalid ID token", "error", err)
		Error(w, http.StatusBadGateway, "The identity provider's answer isn't valid. Sign in again.")
		return
	}
	var cl claims
	var all map[string]any
	if err := idt.Claims(&cl); err != nil || idt.Claims(&all) != nil {
		Error(w, http.StatusBadGateway, "The identity provider's answer isn't valid. Sign in again.")
		return
	}
	groups, found := groupsClaim(all, a.cfg.GroupsClaim)
	if !found || cl.Email == "" {
		// Some IdPs send groups and email only from the user info endpoint.
		if ui, err := p.UserInfo(ctx, oc.TokenSource(ctx, tok)); err == nil {
			var uall map[string]any
			if ui.Claims(&uall) == nil {
				if g, ok := groupsClaim(uall, a.cfg.GroupsClaim); ok && !found {
					groups = g
				}
			}
			if cl.Email == "" && ui.Subject == cl.Subject {
				cl.Email = ui.Email
			}
		}
	}
	a.signIn(w, r, cl, groups, tok.RefreshToken, raw, ls.Next)
}

func groupsClaim(all map[string]any, name string) ([]string, bool) {
	v, ok := all[name]
	if !ok {
		return nil, false
	}
	switch g := v.(type) {
	case string:
		return strings.Fields(strings.ReplaceAll(g, ",", " ")), true
	case []any:
		var out []string
		for _, x := range g {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out, true
	}
	return nil, false
}

func (a *Auth) signIn(w http.ResponseWriter, r *http.Request, cl claims, groups []string, refresh, idToken, next string) {
	relevant, roles := a.cfg.Authorize(groups)
	ev := store.AuditEvent{At: a.now().UTC(), Subject: cl.Subject, Email: cl.Email}
	ev.IP, ev.Remote = ClientIP(r, a.cfg.TrustedProxies)
	if roles == "" {
		ev.Event, ev.Roles, ev.Detail = "denied", "none", "no IdP group grants access"
		a.audit(r.Context(), ev)
		Error(w, http.StatusForbidden, "You are signed in as "+(&Principal{Subject: cl.Subject, Email: cl.Email}).Display()+
			", but none of your groups may use this app. Ask a central admin to add your IdP group to a fleet group or make it an account's admins.")
		return
	}
	p := Principal{Subject: cl.Subject, Email: cl.Email, Name: cl.Name, Groups: relevant,
		Expires: a.now().Add(a.cfg.SessionTTL).Unix(), CSRF: random(), Checked: a.now().Unix(), Refresh: refresh}
	v, err := a.sealSession(&p)
	if err != nil {
		a.cfg.Log.Error("can't make the session", "error", err)
		Error(w, http.StatusInternalServerError, "Can't sign you in: too many IdP groups grant access.")
		return
	}
	a.setCookie(w, a.session, v, int(a.cfg.SessionTTL/time.Second))
	a.keepHint(r.Context(), &p, idToken)
	ev.Event, ev.Roles = "sign-in", roles
	a.audit(r.Context(), ev)
	a.cfg.Log.Info("sign-in", "subject", cl.Subject, "email", cl.Email, "roles", roles)
	http.Redirect(w, r, next, http.StatusFound)
}

// maxCookie keeps the session cookie under browsers' 4096-byte limit, with its name and attributes.
const maxCookie = 3800

// sealSession seals p for the session cookie. When the refresh token makes it too large, the
// session goes without it: the groups are then checked by signing in again.
func (a *Auth) sealSession(p *Principal) (string, error) {
	v, err := a.seal(a.session, p)
	if err == nil && len(v) > maxCookie && p.Refresh != "" {
		a.cfg.Log.Warn("session too large with the refresh token; groups will be checked by signing in again", "subject", p.Subject)
		p.Refresh = ""
		v, err = a.seal(a.session, p)
	}
	if err == nil && len(v) > maxCookie {
		err = errors.New("session too large")
	}
	return v, err
}

// Errors of Session.
var (
	// ErrSignIn: no valid session, or its groups must be checked by signing in again.
	ErrSignIn = errors.New("sign in")
	// ErrNoAccess: the IdP no longer puts the admin in a group that grants access.
	ErrNoAccess = errors.New("no IdP group grants access any more")
)

// Session returns the request's signed-in admin, after checking the admin's IdP groups again when
// the last check is older than GroupRefresh. It may rewrite the session cookie. ErrSignIn means
// sign in (again); ErrNoAccess means the groups no longer grant access, and the session is gone.
func (a *Auth) Session(w http.ResponseWriter, r *http.Request) (*Principal, error) {
	p, ok := a.Principal(r)
	if !ok {
		return nil, ErrSignIn
	}
	now := a.now()
	if now.Sub(time.Unix(p.Checked, 0)) < a.cfg.GroupRefresh {
		return p, nil
	}
	c, _ := r.Cookie(a.session)
	sum := sha256.Sum256([]byte(c.Value))
	key := string(sum[:])
	call := &refreshCall{done: make(chan struct{})}
	if prev, loaded := a.refreshing.LoadOrStore(key, call); loaded {
		call = prev.(*refreshCall)
		select {
		case <-call.done:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	} else {
		call.p, call.cookie, call.err = a.recheck(r, p)
		close(call.done)
		// Keep the result a little for requests that sent the old cookie meanwhile.
		time.AfterFunc(30*time.Second, func() { a.refreshing.Delete(key) })
	}
	switch {
	case errors.Is(call.err, ErrNoAccess), errors.Is(call.err, ErrSignIn):
		a.setCookie(w, a.session, "", -1)
		a.forgetHint(r.Context(), p)
		return nil, call.err
	case call.err != nil:
		// The IdP is down: keep the groups for a while.
		if now.Sub(time.Unix(p.Checked, 0)) < 2*a.cfg.GroupRefresh {
			return p, nil
		}
		a.setCookie(w, a.session, "", -1)
		return nil, ErrSignIn
	}
	a.setCookie(w, a.session, call.cookie, int(call.p.Expires-now.Unix()))
	return call.p, nil
}

type refreshCall struct {
	done   chan struct{}
	p      *Principal
	cookie string
	err    error
}

// recheck asks the IdP for p's groups again, with the refresh token. Its errors: ErrSignIn when
// only a new sign-in can tell, ErrNoAccess, or another error when the IdP can't be reached.
func (a *Auth) recheck(r *http.Request, old *Principal) (*Principal, string, error) {
	p := *old
	groups := a.cfg.DevGroups
	var idToken string
	if !a.Dev() {
		if p.Refresh == "" {
			return nil, "", ErrSignIn
		}
		var rt string
		var err error
		groups, rt, idToken, err = a.refreshGroups(r.Context(), &p)
		if err != nil {
			a.cfg.Log.Warn("can't check the IdP groups again", "subject", p.Subject, "error", err)
			return nil, "", err
		}
		if rt != "" {
			p.Refresh = rt
		}
	}
	relevant, roles := a.cfg.Authorize(groups)
	ev := store.AuditEvent{At: a.now().UTC(), Subject: p.Subject, Email: p.Email}
	if roles == "" {
		ev.Event, ev.Roles, ev.Detail = "denied", "none", "group check: no IdP group grants access any more"
		a.audit(r.Context(), ev)
		a.cfg.Log.Info("access removed", "subject", p.Subject, "email", p.Email)
		return nil, "", ErrNoAccess
	}
	if !slices.Equal(relevant, p.Groups) {
		ev.Event, ev.Roles, ev.Detail = "access-changed", roles, "group check: IdP groups changed"
		a.audit(r.Context(), ev)
		a.cfg.Log.Info("access changed", "subject", p.Subject, "email", p.Email, "roles", roles)
	}
	p.Groups, p.Checked = relevant, a.now().Unix()
	v, err := a.sealSession(&p)
	if err != nil {
		return nil, "", ErrSignIn
	}
	// A fresh ID token is the better hint: some IdPs refuse an expired one.
	a.keepHint(r.Context(), &p, idToken)
	return &p, v, nil
}

// refreshGroups gets p's groups with its refresh token, the new refresh token if the IdP rotated
// it, and the new ID token if the IdP sent one.
func (a *Auth) refreshGroups(ctx context.Context, p *Principal) (groups []string, refresh, idToken string, err error) {
	ctx, cancel := context.WithTimeout(oidc.ClientContext(context.WithoutCancel(ctx), a.cfg.Client), 15*time.Second)
	defer cancel()
	prov, err := a.oidcProvider(ctx)
	if err != nil {
		return nil, "", "", err
	}
	oc := a.oauth(prov)
	tok, err := oc.TokenSource(ctx, &oauth2.Token{RefreshToken: p.Refresh}).Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && (re.ErrorCode == "invalid_grant" || re.Response != nil && re.Response.StatusCode < 500 && re.Response.StatusCode != http.StatusTooManyRequests) {
			return nil, "", "", fmt.Errorf("%w: the IdP refused the refresh token: %w", ErrSignIn, err)
		}
		return nil, "", "", err
	}
	found := false
	raw, _ := tok.Extra("id_token").(string)
	if raw != "" {
		idt, err := prov.Verifier(&oidc.Config{ClientID: a.cfg.ClientID}).Verify(ctx, raw)
		if err != nil {
			return nil, "", "", fmt.Errorf("%w: the refreshed ID token: %w", ErrSignIn, err)
		}
		if idt.Subject != p.Subject {
			return nil, "", "", fmt.Errorf("%w: the refreshed ID token is for another subject", ErrSignIn)
		}
		var all map[string]any
		if idt.Claims(&all) == nil {
			groups, found = groupsClaim(all, a.cfg.GroupsClaim)
		}
	}
	if !found {
		ui, err := prov.UserInfo(ctx, oauth2.StaticTokenSource(tok))
		if err != nil {
			return nil, "", "", err
		}
		var all map[string]any
		if ui.Subject != p.Subject || ui.Claims(&all) != nil {
			return nil, "", "", fmt.Errorf("%w: the userinfo is for another subject or unreadable", ErrSignIn)
		}
		if groups, found = groupsClaim(all, a.cfg.GroupsClaim); !found {
			// Some IdPs leave out an empty claim, others send it only at sign-in: only a new
			// sign-in can tell, and it denies access when the claim is missing there too.
			return nil, "", "", fmt.Errorf("%w: no %q claim in the ID token or userinfo", ErrSignIn, a.cfg.GroupsClaim)
		}
	}
	rt := ""
	if tok.RefreshToken != p.Refresh {
		rt = tok.RefreshToken
	}
	return groups, rt, raw, nil
}

func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request) {
	p, ok := a.Principal(r)
	if ok {
		if !a.CheckCSRF(r, p) {
			Error(w, http.StatusForbidden, "The request didn't come from this app.")
			return
		}
		ev := store.AuditEvent{At: a.now().UTC(), Event: "sign-out", Subject: p.Subject, Email: p.Email}
		ev.IP, ev.Remote = ClientIP(r, a.cfg.TrustedProxies)
		if a.cfg.Authorize != nil {
			_, ev.Roles = a.cfg.Authorize(p.Groups)
		}
		a.audit(r.Context(), ev)
	}
	a.setCookie(w, a.session, "", -1)
	if !ok || !a.cfg.IdPLogout {
		http.Redirect(w, r, "/signed-out", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, a.idpLogoutURL(r.Context(), p), http.StatusSeeOther)
}

// idpLogoutURL is where Sign out sends the browser to end the session at the IdP too: its
// end_session_endpoint, which sends it back to /signed-out. Without the endpoint the app signs out
// alone and says so.
func (a *Auth) idpLogoutURL(ctx context.Context, p *Principal) string {
	hint := a.takeHint(ctx, p)
	prov, err := a.oidcProvider(ctx)
	if err != nil {
		a.cfg.Log.Warn("sign-out: the identity provider can't be reached; signed out of the app only", "error", err)
		return "/signed-out?idp=unavailable"
	}
	u, err := url.Parse(endSession(prov))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "/signed-out?idp=unavailable"
	}
	q := u.Query()
	q.Set("client_id", a.cfg.ClientID)
	q.Set("post_logout_redirect_uri", a.origin+"/signed-out")
	if hint != "" {
		q.Set("id_token_hint", hint)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func endSession(p *oidc.Provider) string {
	var d struct {
		EndSession string `json:"end_session_endpoint"`
	}
	_ = p.Claims(&d)
	return d.EndSession
}

// FormActions are the origins, besides the app's, that the Sign out form may end up at: the IdP's,
// when Sign out ends the IdP session too. Pages allow them in their CSP form-action, which browsers
// apply to the form's redirects.
func (a *Auth) FormActions() []string {
	if !a.cfg.IdPLogout {
		return nil
	}
	var out []string
	add := func(raw string) {
		if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
			if o := u.Scheme + "://" + u.Host; o != a.origin && !slices.Contains(out, o) {
				out = append(out, o)
			}
		}
	}
	add(a.cfg.Issuer)
	a.mu.Lock()
	prov := a.provider
	a.mu.Unlock()
	if prov != nil {
		add(endSession(prov))
	}
	return out
}

// hintID keys a session's logout hint: a hash of the session's CSRF token, which is random per
// session and kept across group checks, so the cookie needs nothing more and the database doesn't
// hold the token itself.
func hintID(p *Principal) string {
	sum := sha256.Sum256([]byte("logout-hint\x00" + p.CSRF))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// keepHint stores the session's ID token for signing out at the IdP, sealed. On failure, signing
// out goes without id_token_hint: most IdPs then ask the admin to confirm.
func (a *Auth) keepHint(ctx context.Context, p *Principal, idToken string) {
	if !a.cfg.IdPLogout || idToken == "" {
		return
	}
	id := hintID(p)
	sealed, err := a.seal("logout-hint:"+id, idToken)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err = a.cfg.LogoutHints.PutLogoutHint(ctx, id, sealed, time.Unix(p.Expires, 0))
	}
	if err != nil {
		a.cfg.Log.Warn("can't keep the ID token for signing out at the IdP", "subject", p.Subject, "error", err)
	}
}

// takeHint deletes the session's ID token and returns it ("" when there is none).
func (a *Auth) takeHint(ctx context.Context, p *Principal) string {
	id := hintID(p)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	sealed, err := a.cfg.LogoutHints.TakeLogoutHint(ctx, id, a.now())
	if err != nil {
		a.cfg.Log.Warn("can't read the ID token for signing out at the IdP", "subject", p.Subject, "error", err)
	}
	var tok string
	if sealed == "" || a.open("logout-hint:"+id, sealed, &tok) != nil {
		return ""
	}
	return tok
}

// forgetHint deletes the hint of a session that ended without Sign out.
func (a *Auth) forgetHint(ctx context.Context, p *Principal) {
	if !a.cfg.IdPLogout {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := a.cfg.LogoutHints.DeleteLogoutHint(ctx, hintID(p)); err != nil {
		a.cfg.Log.Warn("can't delete the ID token kept for signing out at the IdP", "subject", p.Subject, "error", err)
	}
}

// HintCleanup is how often expired sessions' ID tokens are deleted.
const HintCleanup = time.Hour

// Run deletes the ID tokens of expired sessions every HintCleanup until ctx ends. Every replica
// may run it: the deletes are idempotent.
func (a *Auth) Run(ctx context.Context) {
	if !a.cfg.IdPLogout {
		return
	}
	t := time.NewTicker(HintCleanup)
	defer t.Stop()
	for {
		a.cleanHints(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *Auth) cleanHints(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	n, err := a.cfg.LogoutHints.DeleteExpiredLogoutHints(ctx, a.now())
	switch {
	case err != nil && ctx.Err() == nil:
		a.cfg.Log.Warn("can't delete expired ID tokens", "error", err)
	case n > 0:
		a.cfg.Log.Debug("deleted expired ID tokens", "count", n)
	}
}

func (a *Auth) audit(ctx context.Context, e store.AuditEvent) {
	if a.cfg.Audit != nil {
		a.cfg.Audit(context.WithoutCancel(ctx), e)
	}
}

// ClientIP is the request's client for the audit log, and the raw addresses it came from. It
// believes X-Forwarded-For only from a trusted proxy, and then takes the rightmost address that
// isn't a trusted proxy: the leftmost ones are whatever the client chose to send.
func ClientIP(r *http.Request, trusted []netip.Prefix) (ip, raw string) {
	raw = r.RemoteAddr
	fwd := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	if fwd != "" {
		raw += " (forwarded for " + fwd + ")"
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr, raw
	}
	addr := peer.Addr().Unmap()
	isTrusted := func(a netip.Addr) bool {
		for _, p := range trusted {
			if p.Contains(a) {
				return true
			}
		}
		return false
	}
	if fwd == "" || !isTrusted(addr) {
		return addr.String(), raw
	}
	hops := strings.Split(fwd, ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			// A malformed hop: what the last trusted proxy saw is all that's known.
			break
		}
		addr = a.Unmap()
		if !isTrusted(addr) {
			break
		}
	}
	return addr.String(), raw
}

func (a *Auth) oauth(p *oidc.Provider) *oauth2.Config {
	ep := p.Endpoint()
	ep.AuthStyle = a.authStyle(p)
	return &oauth2.Config{ClientID: a.cfg.ClientID, ClientSecret: a.cfg.ClientSecret, Endpoint: ep,
		RedirectURL: a.origin + "/callback", Scopes: a.cfg.Scopes}
}

// authStyle is how the client authenticates at the token endpoint, from the IdP's discovery
// document. Left to auto-detect, oauth2 sends a failed request again the other way, which uses an
// authorization code or a rotating refresh token twice: the IdP then rejects the second and hides
// why it refused the first, and may revoke what the code gave (RFC 6749, section 4.1.2).
func (a *Auth) authStyle(p *oidc.Provider) oauth2.AuthStyle {
	if a.cfg.ClientSecret == "" {
		return oauth2.AuthStyleInParams
	}
	var d struct {
		Methods []string `json:"token_endpoint_auth_methods_supported"`
	}
	_ = p.Claims(&d)
	// client_secret_basic is the default when the IdP doesn't say (OpenID Connect Discovery 1.0).
	if len(d.Methods) > 0 && !slices.Contains(d.Methods, "client_secret_basic") && slices.Contains(d.Methods, "client_secret_post") {
		return oauth2.AuthStyleInParams
	}
	return oauth2.AuthStyleInHeader
}

// oidcProvider discovers the IdP on first use, and again after a failure, so the app starts while
// the IdP is down.
func (a *Auth) oidcProvider(ctx context.Context) (*oidc.Provider, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.provider != nil {
		return a.provider, nil
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(context.WithoutCancel(ctx), a.cfg.Client), 15*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(ctx, a.cfg.Issuer)
	if err != nil {
		return nil, err
	}
	if a.cfg.IdPLogout && endSession(p) == "" {
		a.cfg.Log.Error("signing out at the IdP is on, but the IdP advertises no end_session_endpoint: Sign out signs out of the app only",
			"issuer", a.cfg.Issuer)
	}
	a.provider = p
	return p, nil
}

func (a *Auth) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true,
		Secure: a.secure, SameSite: http.SameSiteLaxMode})
}

// seal encrypts v; name is authenticated too, so one cookie can't stand in for another.
func (a *Auth) seal(name string, v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, a.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return base64.RawURLEncoding.EncodeToString(a.aead.Seal(nonce, nonce, b, []byte(name))), nil
}

func (a *Auth) open(name, s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) < a.aead.NonceSize() {
		return errors.New("bad cookie")
	}
	plain, err := a.aead.Open(nil, b[:a.aead.NonceSize()], b[a.aead.NonceSize():], []byte(name))
	if err != nil {
		return errors.New("bad cookie")
	}
	return json.Unmarshal(plain, v)
}

func random() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Error writes a plain error page.
func Error(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">`+
		`<title>%d %s · Bedrock fleet</title><link rel="icon" type="image/svg+xml" href="/static/suse-chameleon-light.svg"><link rel="stylesheet" href="/static/app.css"><script src="/static/theme.js"></script></head>`+
		`<body><main class="plain"><a class="logo" href="/"><img class="on-light" src="/static/suse-chameleon-light.svg" alt="SUSE" width="42" height="22">`+
		`<img class="on-dark" src="/static/suse-chameleon-dark.svg" alt="SUSE" width="42" height="22">Bedrock Fleet</a><div class="card"><h1>%s</h1><p>%s</p>`+
		`<p><a class="btn" href="/">Back to the fleet</a></p></div></main></body></html>`,
		code, http.StatusText(code), http.StatusText(code), html.EscapeString(msg))
}
