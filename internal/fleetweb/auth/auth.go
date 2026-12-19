// Package auth signs people in to the fleet web app with their AWS identity and keeps them signed
// in with an encrypted, authenticated session cookie.
//
// The sign-in is the one Vault and EKS use: `bedrock-fleet web login` (or `bedrock web login`)
// signs an sts:GetCallerIdentity request with the person's AWS credentials and posts it, unsent, to
// /api/login/aws. The app checks the request is for an official STS endpoint and for this app
// (a signed X-Bedrock-Fleet-Server header), that it's fresh and its nonce unused, sends it to STS,
// and gets back who signed it. The credentials never reach the app; the signature can't be used
// for anything but asking STS who signed it. The app answers with a one-time code that the browser
// exchanges, once and within a minute, for the session cookie. The session holds only who the
// person is; what they may see is resolved on every request.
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
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// Principal is a signed-in person: the AWS identity that signed the sign-in request.
type Principal struct {
	// ARN is what STS returned: arn:aws:sts::<account>:assumed-role/<role>/<session>, an IAM
	// user's ARN or the account root's.
	ARN     string `json:"arn"`
	UserID  string `json:"uid,omitempty"`
	Expires int64  `json:"exp"`
	// IssuedAt is when the person signed in (0 for sessions from before it was kept).
	IssuedAt int64 `json:"iat,omitempty"`
	// CSRF is the session's token for forms.
	CSRF string `json:"csrf"`
	// ViewAsGroup, when non-empty, narrows a global admin's session to preview that group's
	// group-admin view. Stored inside the authenticated session cookie and cleared on sign-in
	// and sign-out.
	ViewAsGroup string `json:"view_as_group,omitempty"`
	// View, when non-empty, narrows the session to the view the CLI requested (setup, account,
	// fleet, or user). Stored inside the authenticated session cookie alongside ViewAsGroup.
	View weblogin.View `json:"view,omitempty"`
}

// Caller is the principal's parsed identity.
func (p *Principal) Caller() fleet.Caller {
	c, _ := fleet.ParseCaller(p.ARN)
	return c
}

// Display is the person's name for the page: the role session name (usually the email for IAM
// Identity Center), else the role or user name.
func (p *Principal) Display() string {
	if d := p.Caller().Display(); d != "" {
		return d
	}
	return p.ARN
}

// Config configures sign-in.
type Config struct {
	// BaseURL is the app's external URL. Sign-in requests must be signed for it.
	BaseURL       string
	SessionSecret []byte
	// SessionTTL defaults to 8 hours.
	SessionTTL time.Duration
	// DevRole, when set, replaces the AWS sign-in: /login signs in a local developer as this role
	// (or IAM user) ARN. Only for a base URL on localhost.
	DevRole string
	// STS checks sign-in requests. Required unless DevRole is set.
	STS *Verifier
	// Tickets keeps the sign-in nonces and one-time codes, shared by the replicas. The store
	// implements it.
	Tickets Tickets
	// Authorize says what the caller may see for the requested view, for sign-in and the audit log.
	// deny is non-empty when the caller has other access in the fleet but not for view (the sign-in
	// endpoint refuses it with 403 and records a denied audit event). Both "" means no access at all.
	Authorize func(c fleet.Caller, view weblogin.View) (roles, deny string)
	// TrustedProxies are the proxies whose X-Forwarded-For the audit log believes.
	TrustedProxies []netip.Prefix
	// Audit records sign-ins, sign-outs and denied sign-ins.
	Audit func(ctx context.Context, e store.AuditEvent)
	Log   *slog.Logger
	// Now is the clock (default time.Now).
	Now func() time.Time
}

// Tickets keeps sign-in state that every replica must see.
type Tickets interface {
	// UseNonce records a sign-in request's nonce until expires; false if it was used already.
	UseNonce(ctx context.Context, nonce string, expires time.Time) (bool, error)
	PutLoginCode(ctx context.Context, id, sealed string, expires time.Time) error
	// TakeLoginCode deletes a code and returns what it holds ("" when there is none or it expired).
	TakeLoginCode(ctx context.Context, id string, now time.Time) (string, error)
	DeleteExpiredLogins(ctx context.Context, now time.Time) (int64, error)
}

// Auth handles sign-in and sessions.
type Auth struct {
	cfg     Config
	aead    cipher.AEAD
	secure  bool
	origin  string
	session string
}

func (a *Auth) now() time.Time { return a.cfg.Now() }

// MinSecret is the shortest session secret accepted.
const MinSecret = 32

// CodeTTL is how long the one-time sign-in code lasts.
const CodeTTL = time.Minute

// New checks cfg and returns the handler.
func New(cfg Config) (*Auth, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return nil, errors.New("base URL: want https://host[:port]")
	}
	local := IsLocalHost(u.Hostname())
	if u.Scheme == "http" && !local {
		return nil, errors.New("base URL: use https, or http only on localhost")
	}
	if cfg.DevRole != "" {
		if !local {
			return nil, errors.New("dev sign-in is only for a base URL on localhost")
		}
		if err := fleet.CheckRole(cfg.DevRole); err != nil || strings.Contains(cfg.DevRole, "*") {
			return nil, errors.New("dev role: want an IAM role or user ARN, without *")
		}
	} else if cfg.STS == nil || cfg.Tickets == nil {
		return nil, errors.New("AWS sign-in needs the STS verifier and a store")
	}
	if len(cfg.SessionSecret) < MinSecret {
		return nil, fmt.Errorf("session secret: at least %d bytes", MinSecret)
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 8 * time.Hour
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Authorize == nil {
		cfg.Authorize = func(fleet.Caller, weblogin.View) (string, string) { return "", "" }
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
	a := &Auth{cfg: cfg, aead: aead, secure: u.Scheme == "https", origin: u.Scheme + "://" + u.Host, session: "bedrock-fleet"}
	switch {
	case a.secure:
		a.session = "__Host-" + a.session
	case u.Port() != "":
		// Cookies ignore the port: two apps on one plain-HTTP host (local runs) would sign each
		// other out without a cookie of their own.
		a.session += "-" + u.Port()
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

// roleParts splits arn:<partition>:iam::<account>:role/[path/]<name>.
func roleParts(arn string) (partition, account, name string, ok bool) {
	f := strings.SplitN(arn, ":", 6)
	if len(f) != 6 || f[0] != "arn" || f[2] != "iam" || !strings.HasPrefix(f[5], "role/") {
		return "", "", "", false
	}
	return f[1], f[4], f[5][strings.LastIndex(f[5], "/")+1:], true
}

// Dev reports whether the dev sign-in replaces the AWS sign-in.
func (a *Auth) Dev() bool { return a.cfg.DevRole != "" }

// Origin is the app's origin (scheme://host[:port]), which sign-in requests are signed for.
func (a *Auth) Origin() string { return a.origin }

// Routes adds the sign-in and sign-out routes. GET /login is the page's: it explains how to sign
// in, except with the dev sign-in.
func (a *Auth) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+weblogin.Path, a.handleAWS)
	mux.HandleFunc("GET /login/aws", a.handleCode)
	mux.HandleFunc("POST /logout", a.handleLogout)
	mux.HandleFunc("GET /logout", a.handleLogoutPage)
	if a.Dev() {
		mux.HandleFunc("GET /login", a.handleDev)
	}
}

// Principal returns the request's signed-in person.
func (a *Auth) Principal(r *http.Request) (*Principal, bool) {
	c, err := r.Cookie(a.session)
	if err != nil {
		return nil, false
	}
	var p Principal
	if err := a.open(a.session, c.Value, &p); err != nil || a.now().Unix() >= p.Expires || p.ARN == "" {
		return nil, false
	}
	if _, err := fleet.ParseCaller(p.ARN); err != nil {
		return nil, false
	}
	return &p, true
}

// ErrSignIn: no valid session.
var ErrSignIn = errors.New("sign in")

// Session returns the request's signed-in person, or ErrSignIn.
func (a *Auth) Session(_ http.ResponseWriter, r *http.Request) (*Principal, error) {
	if p, ok := a.Principal(r); ok {
		return p, nil
	}
	return nil, ErrSignIn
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

// LoginRequest is the body of POST /api/login/aws: a signed, unsent sts:GetCallerIdentity request.
type LoginRequest = weblogin.LoginRequest

// LoginResponse answers it.
type LoginResponse = weblogin.LoginResponse

func jsonError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (a *Auth) handleAWS(w http.ResponseWriter, r *http.Request) {
	if a.Dev() {
		jsonError(w, http.StatusNotFound, "this app uses the dev sign-in: open "+a.origin+"/login")
		return
	}
	var req LoginRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "the body must be a signed sts:GetCallerIdentity request")
		return
	}
	var view weblogin.View
	if req.View != nil {
		if err := req.View.Check(); err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		view = *req.View
	}
	id, err := a.cfg.STS.Verify(r.Context(), a.origin, req)
	ev := store.AuditEvent{At: a.now().UTC()}
	ev.IP, ev.Remote = ClientIP(r, a.cfg.TrustedProxies)
	if err != nil {
		var ve *VerifyError
		if errors.As(err, &ve) {
			a.cfg.Log.Warn("sign-in request refused", "reason", ve.Msg, "ip", ev.IP)
			jsonError(w, ve.Code, ve.Msg)
			return
		}
		a.cfg.Log.Error("sign-in: STS can't be reached", "error", err)
		jsonError(w, http.StatusBadGateway, "AWS STS can't be reached; try again in a minute")
		return
	}
	c, _ := fleet.ParseCaller(id.ARN)
	roles, deny := a.cfg.Authorize(c, view)
	if deny != "" {
		aev := a.event(r, c, id.ARN)
		aev.Event, aev.Roles, aev.Detail = "denied", "none", deny
		if !view.Empty() {
			aev.Detail = "view " + view.String() + ": " + deny
		}
		a.audit(r.Context(), aev)
		a.cfg.Log.Warn("sign-in request denied for view", "arn", id.ARN, "view", view.String(), "reason", deny)
		jsonError(w, http.StatusForbidden, deny)
		return
	}
	p := Principal{ARN: id.ARN, UserID: id.UserID, View: view}
	code := random()
	sealed, err := a.seal("login-code:"+codeID(code), p)
	if err == nil {
		err = a.cfg.Tickets.PutLoginCode(r.Context(), codeID(code), sealed, a.now().Add(CodeTTL))
	}
	if err != nil {
		a.cfg.Log.Error("sign-in: can't keep the code", "error", err)
		jsonError(w, http.StatusServiceUnavailable, "the app can't sign you in now; try again in a minute")
		return
	}
	a.cfg.Log.Info("sign-in request verified", "arn", id.ARN, "roles", roles, "view", view.String())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(LoginResponse{ARN: id.ARN, Roles: roles, URL: a.origin + "/login/aws?code=" + url.QueryEscape(code)})
}

// codeID is what the store keys a code by, so that the database doesn't hold usable codes.
func codeID(code string) string {
	sum := sha256.Sum256([]byte("login-code\x00" + code))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (a *Auth) handleCode(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	var p Principal
	var sealed string
	var err error
	if code != "" && len(code) < 128 {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		sealed, err = a.cfg.Tickets.TakeLoginCode(ctx, codeID(code), a.now())
		cancel()
	}
	if err != nil {
		a.cfg.Log.Error("sign-in: can't read the code", "error", err)
		Error(w, http.StatusServiceUnavailable, "The app can't sign you in now. Try again in a minute.")
		return
	}
	if sealed == "" || a.open("login-code:"+codeID(code), sealed, &p) != nil {
		ErrorTitled(w, http.StatusBadRequest, "Sign-in link expired", "This sign-in link was used already or has expired. Run web login again.")
		return
	}
	a.signIn(w, r, p, "/")
}

func (a *Auth) handleDev(w http.ResponseWriter, r *http.Request) {
	arn := a.cfg.DevRole
	// A role signs in as a session of that role, like the AWS sign-in.
	if p, acct, name, ok := roleParts(arn); ok {
		arn = fmt.Sprintf("arn:%s:sts::%s:assumed-role/%s/dev@localhost", p, acct, name)
	}
	a.cfg.Log.Warn("dev sign-in: anyone who can reach this address is signed in", "arn", arn)
	a.signIn(w, r, Principal{ARN: arn}, SafeNext(r.URL.Query().Get("next")))
}

func (a *Auth) signIn(w http.ResponseWriter, r *http.Request, p Principal, next string) {
	c, err := fleet.ParseCaller(p.ARN)
	if err != nil {
		Error(w, http.StatusBadRequest, "This identity can't sign in: "+err.Error())
		return
	}
	p.IssuedAt, p.Expires, p.CSRF = a.now().Unix(), a.now().Add(a.cfg.SessionTTL).Unix(), random()
	ev := a.event(r, c, p.ARN)
	roles, deny := a.cfg.Authorize(c, p.View)
	v, err := a.seal(a.session, p)
	if err != nil {
		Error(w, http.StatusInternalServerError, "Can't sign you in.")
		return
	}
	// A person without access gets a session too: every page then says who they are and how to get
	// access, and the access is resolved again on every request.
	a.setCookie(w, a.session, v, int(a.cfg.SessionTTL/time.Second))
	// One-shot marker read and cleared by app.js so in-app Back/Forward starts empty after a fresh
	// sign-in and never reaches pages visited before that sign-in.
	a.setFreshLoginCookie(w, 300)
	if roles == "" {
		ev.Event, ev.Roles = "denied", "none"
		if deny != "" {
			ev.Detail = deny
		} else {
			ev.Detail = "no access for " + p.ARN
		}
		if !p.View.Empty() {
			ev.Detail = "view " + p.View.String() + ": " + ev.Detail
		}
	} else {
		ev.Event, ev.Roles = "sign-in", roles
		if !p.View.Empty() {
			ev.Detail = "view " + p.View.String()
		}
	}
	a.audit(r.Context(), ev)
	a.cfg.Log.Info(ev.Event, "arn", p.ARN, "roles", ev.Roles, "view", p.View.String())
	http.Redirect(w, r, next, http.StatusFound)
}

// event is an audit event for c: the subject is the caller's role (or user) ARN, the person the
// session name.
func (a *Auth) event(r *http.Request, c fleet.Caller, raw string) store.AuditEvent {
	ev := store.AuditEvent{At: a.now().UTC(), Subject: c.ARN, Email: c.Display()}
	if ev.Subject == "" {
		ev.Subject = raw
	}
	ev.IP, ev.Remote = ClientIP(r, a.cfg.TrustedProxies)
	return ev
}

func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request) {
	if p, ok := a.Principal(r); ok {
		if !a.CheckCSRF(r, p) {
			// Usually a page from an older session (signed in again since, in another tab): ask
			// again with this session's token rather than end on an error.
			http.Redirect(w, r, "/logout", http.StatusSeeOther)
			return
		}
		c := p.Caller()
		ev := a.event(r, c, p.ARN)
		roles, _ := a.cfg.Authorize(c, p.View)
		ev.Event, ev.Roles = "sign-out", roles
		if ev.Roles == "" {
			ev.Roles = "none"
		}
		if !p.View.Empty() {
			ev.Detail = "view " + p.View.String()
		}
		a.audit(r.Context(), ev)
	}
	a.setCookie(w, a.session, "", -1)
	a.setFreshLoginCookie(w, -1)
	http.Redirect(w, r, "/signed-out", http.StatusSeeOther)
}

// SetViewAs updates the session cookie's ViewAsGroup for a global admin and writes an audit event.
// Passing group == "" exits preview mode.
func (a *Auth) SetViewAs(w http.ResponseWriter, r *http.Request, p *Principal, group string) error {
	prev := p.ViewAsGroup
	next := *p
	next.ViewAsGroup = group
	maxAge := int(time.Unix(next.Expires, 0).Sub(a.now()).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	v, err := a.seal(a.session, next)
	if err != nil {
		return err
	}
	a.setCookie(w, a.session, v, maxAge)
	c := next.Caller()
	ev := a.event(r, c, next.ARN)
	ev.Roles = "global"
	if group != "" {
		ev.Event = "view-as"
		ev.Detail = "viewing as group admin of " + group
	} else {
		ev.Event = "view-as-exit"
		if prev != "" {
			ev.Detail = "exited view as group admin of " + prev
		} else {
			ev.Detail = "exited view as group admin"
		}
	}
	a.audit(r.Context(), ev)
	a.cfg.Log.Info(ev.Event, "arn", next.ARN, "group", group, "prev", prev)
	return nil
}

// Cleanup is how often expired nonces and codes are deleted.
const Cleanup = 10 * time.Minute

// Run deletes expired nonces and codes every Cleanup until ctx ends. Every replica may run it: the
// deletes are idempotent.
func (a *Auth) Run(ctx context.Context) {
	if a.cfg.Tickets == nil {
		return
	}
	t := time.NewTicker(Cleanup)
	defer t.Stop()
	for {
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		n, err := a.cfg.Tickets.DeleteExpiredLogins(cctx, a.now())
		cancel()
		switch {
		case err != nil && ctx.Err() == nil:
			a.cfg.Log.Warn("can't delete expired sign-in nonces and codes", "error", err)
		case n > 0:
			a.cfg.Log.Debug("deleted expired sign-in nonces and codes", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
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

func (a *Auth) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true,
		Secure: a.secure, SameSite: http.SameSiteLaxMode})
}

// FreshLoginCookie is the non-HttpOnly one-shot cookie set on sign-in and consumed by app.js to
// reset the tab's in-app page history stack.
const FreshLoginCookie = "bedrock_fleet_fresh_login"

func (a *Auth) setFreshLoginCookie(w http.ResponseWriter, maxAge int) {
	val := "1"
	if maxAge < 0 {
		val = ""
	}
	http.SetCookie(w, &http.Cookie{Name: FreshLoginCookie, Value: val, Path: "/", MaxAge: maxAge,
		HttpOnly: false, Secure: a.secure, SameSite: http.SameSiteLaxMode})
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
// handleLogoutPage asks to sign out, with the session's CSRF token: where a sign-out whose token
// doesn't match lands.
func (a *Auth) handleLogoutPage(w http.ResponseWriter, r *http.Request) {
	p, ok := a.Principal(r)
	if !ok {
		http.Redirect(w, r, "/signed-out", http.StatusSeeOther)
		return
	}
	who := p.Caller().Display()
	if who == "" {
		who = p.ARN
	}
	plainPage(w, http.StatusOK, "Sign out?", `<h1>Sign out?</h1><p>Sign out <strong>`+html.EscapeString(who)+`</strong> of Bedrock Fleet. `+
		`This page was opened from an older session, so the app asks once more.</p>`+
		`<form method="post" action="/logout" class="actions"><input type="hidden" name="csrf" value="`+html.EscapeString(p.CSRF)+`">`+
		`<button type="submit" class="btn">Sign out</button><a class="btn ghost" href="/">Stay signed in</a></form>`)
}

func Error(w http.ResponseWriter, code int, msg string) {
	ErrorTitled(w, code, http.StatusText(code), msg)
}

// ErrorTitled writes a plain error page with its own heading.
func ErrorTitled(w http.ResponseWriter, code int, title, msg string) {
	plainPage(w, code, fmt.Sprintf("%d %s", code, http.StatusText(code)), `<h1>`+html.EscapeString(title)+`</h1><p>`+html.EscapeString(msg)+`</p>`+
		`<p><a class="btn" href="/">Back to the fleet</a></p>`)
}

// plainPage writes a standalone page: the brand over one card holding body, which is HTML.
func plainPage(w http.ResponseWriter, code int, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">`+
		`<title>%s · Bedrock fleet</title><link rel="icon" type="image/svg+xml" href="/static/suse-chameleon-light.svg"><link rel="stylesheet" href="/static/app.css"><script src="/static/theme.js"></script></head>`+
		`<body><main class="plain"><a class="logo" href="/"><img class="on-light" src="/static/suse-chameleon-light.svg" alt="SUSE" width="42" height="22">`+
		`<img class="on-dark" src="/static/suse-chameleon-dark.svg" alt="SUSE" width="42" height="22">Bedrock Fleet</a><div class="card">%s</div></main></body></html>`,
		html.EscapeString(title), body)
}
