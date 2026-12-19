// Package web serves the fleet web app's pages: the views of fleet report, scoped to the signed-in
// admin, as HTML and CSV, and the health endpoints.
package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/auth"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/ingest"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

//go:embed templates/*.html static
var assets embed.FS

// Server serves the app.
type Server struct {
	Auth *auth.Auth
	Data interface {
		Current() *data.Snapshot
		Err() error
	}
	// Ingest reports the ingest mode; nil when this process doesn't ingest.
	Ingest interface{ Status() ingest.Status }
	Store  interface {
		Ping(ctx context.Context) error
		AuditLog(ctx context.Context, f store.AuditFilter) ([]store.AuditEvent, error)
		AuditOptions(ctx context.Context) (events, people []string, err error)
		LastSignIns(ctx context.Context) ([]store.AuditEvent, error)
	}
	// AuditRetention is how long sign-ins are kept (0: forever), for the Sign-ins page.
	AuditRetention time.Duration
	// GlobalRoles are the role (or user) ARNs of the global admins; * matches in a role name.
	GlobalRoles []string
	// AccountNames are names shown next to account IDs; they win over the names of the account
	// admin mappings (see names).
	AccountNames map[string]string
	Version      string
	Now          func() time.Time
	Log          *slog.Logger

	tmpl *template.Template
	// merged caches names for one snapshot generation.
	merged atomic.Pointer[mergedNames]
	// hashes are the static files' content hashes, for cache-busting URLs.
	hashes map[string]string
	gz     sync.Map
}

// Handler returns the app's routes, with the security headers.
func (s *Server) Handler() http.Handler {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
	static, _ := fs.Sub(assets, "static")
	s.hashes = map[string]string{}
	_ = fs.WalkDir(static, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := fs.ReadFile(static, p)
			h := sha256.Sum256(b)
			s.hashes[p] = hex.EncodeToString(h[:6])
		}
		return nil
	})
	s.tmpl = template.Must(template.New("").Funcs(s.funcs()).ParseFS(assets, "templates/*.html"))
	mux := http.NewServeMux()
	s.Auth.Routes(mux)
	mux.Handle("GET /static/", http.StripPrefix("/static/", s.staticFiles(static)))
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /signed-out", s.signedOut)
	if !s.Auth.Dev() {
		mux.HandleFunc("GET /login", s.login)
	}
	mux.HandleFunc("GET /me", s.me)
	mux.HandleFunc("GET /profile", s.profile)
	mux.HandleFunc("GET /audit", s.audit)
	mux.HandleFunc("GET /access", s.access)
	mux.HandleFunc("POST /view-as", s.viewAs)
	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /api/dashboard", s.dashboardAPI)
	mux.HandleFunc("GET /api/search", s.searchAPI)
	mux.HandleFunc("GET /setups/{account}/{id}", s.setup)
	mux.HandleFunc("GET /api/setups/{account}/{id}", s.setupAPI)
	for _, v := range Views {
		if v != "day" && v != "month" {
			mux.HandleFunc("GET /"+v+"s", s.report)
		}
	}
	// Days and months are one page, Spend over time; the old paths keep bookmarks and scripts working.
	mux.HandleFunc("GET /spend", s.report)
	mux.HandleFunc("GET /days", spendRedirect("day"))
	mux.HandleFunc("GET /months", spendRedirect("month"))
	mux.HandleFunc("GET /", s.notFound)
	return headers(mux)
}

// staticFiles serves the embedded files. A URL with the file's hash (?h=, from the asset template
// function) is cached for a year; scripts and styles are gzipped once, in memory.
func (s *Server) staticFiles(static fs.FS) http.Handler {
	files := http.FileServerFS(static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		h, ok := s.hashes[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("h") == h {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		w.Header().Set("ETag", `"`+h+`"`)
		compressible := strings.HasSuffix(name, ".js") || strings.HasSuffix(name, ".css")
		if !compressible || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			files.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Header.Get("If-None-Match") == `"`+h+`"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		z, ok := s.gz.Load(name)
		if !ok {
			b, _ := fs.ReadFile(static, name)
			var buf bytes.Buffer
			zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			_, _ = zw.Write(b)
			_ = zw.Close()
			z, _ = s.gz.LoadOrStore(name, buf.Bytes())
		}
		ct := "text/css; charset=utf-8"
		if strings.HasSuffix(name, ".js") {
			ct = "text/javascript; charset=utf-8"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(z.([]byte))
	})
}

// asset is the URL of a static file with its hash.
func (s *Server) asset(name string) string { return "/static/" + name + "?h=" + s.hashes[name] }

// headers sets the security headers. formActions are the other origins forms may end up at.
func headers(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "same-origin")
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			hd.Set("Strict-Transport-Security", "max-age=31536000")
		}
		h.ServeHTTP(w, r)
	})
}

// session is the signed-in admin and what they may see, or an error page already written: a
// Bedrock user without an admin scope goes to My usage, anyone else without access gets the
// no-access page.
func (s *Server) session(w http.ResponseWriter, r *http.Request) (*auth.Principal, *data.View, bool) {
	return s.sessionFor(w, r, false)
}

// sessionFor is session; for the API (api), errors are JSON and a missing session is a 401, not a
// redirect.
func (s *Server) sessionFor(w http.ResponseWriter, r *http.Request, api bool) (*auth.Principal, *data.View, bool) {
	p, snap, access, ok := s.signedIn(w, r, api)
	if !ok {
		return nil, nil, false
	}
	if !access.Admin() {
		switch {
		case api || r.URL.Query().Has("format"):
			s.fail(w, true, http.StatusForbidden, "only admins may use this")
		case access.Self.Role != "":
			http.Redirect(w, r, "/me", http.StatusFound)
		default:
			s.noAccess(w, r, p)
		}
		return nil, nil, false
	}
	return p, snap.For(access), true
}

// signedIn is the signed-in person, the snapshot and their access, which may be none; or an error
// already written.
func (s *Server) signedIn(w http.ResponseWriter, r *http.Request, api bool) (*auth.Principal, *data.Snapshot, data.Access, bool) {
	p, err := s.Auth.Session(w, r)
	if err != nil {
		if api {
			s.fail(w, true, http.StatusUnauthorized, "sign in first")
			return nil, nil, data.Access{}, false
		}
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return nil, nil, data.Access{}, false
	}
	snap := s.Data.Current()
	if snap == nil {
		w.Header().Set("Retry-After", "30")
		if !api {
			auth.ErrorTitled(w, http.StatusServiceUnavailable, "Still loading", "The app is still loading the reports. Try again in a minute.")
		} else {
			s.fail(w, api, http.StatusServiceUnavailable, "The app is still loading the reports. Try again in a minute.")
		}
		return nil, nil, data.Access{}, false
	}
	access := data.Resolve(p.Caller(), s.GlobalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles)
	access, _ = data.Narrow(access, p.Caller(), snap.Groups, p.View)
	if p.ViewAsGroup != "" {
		if access.Global && groupExists(snap.Groups, p.ViewAsGroup) {
			access = data.Access{Groups: []string{p.ViewAsGroup}}
		} else {
			p.ViewAsGroup = ""
		}
	}
	return p, snap, access, true
}

// partialAccountNote returns a notice when an account-admin session has only setup-level access in
// an account (fewer setups visible than exist in that account).
func partialAccountNote(targets []string, visible, all []fleet.Report) string {
	whole := map[string]bool{}
	for _, t := range targets {
		if !strings.Contains(t, "/") {
			whole[t] = true
		}
	}
	partial := map[string]bool{}
	for _, t := range targets {
		if acct, _, ok := strings.Cut(t, "/"); ok && !whole[acct] {
			partial[acct] = true
		}
	}
	if len(partial) == 0 {
		return ""
	}
	var vis, tot int
	for _, r := range visible {
		if partial[r.Account] {
			vis++
		}
	}
	for _, r := range all {
		if partial[r.Account] {
			tot++
		}
	}
	if tot <= vis {
		return ""
	}
	if len(partial) == 1 {
		return fmt.Sprintf("You can see %d of %d setups in this account.", vis, tot)
	}
	return fmt.Sprintf("You can see %d of %d setups in these accounts.", vis, tot)
}

func groupExists(groups []fleet.Group, name string) bool {
	for _, g := range groups {
		if g.Name == name {
			return true
		}
	}
	return false
}

// viewAs lets a global admin enter, switch, or exit "View as group admin of X" preview mode.
func (s *Server) viewAs(w http.ResponseWriter, r *http.Request) {
	p, err := s.Auth.Session(w, r)
	if err != nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	if !s.Auth.CheckCSRF(r, p) {
		auth.Error(w, http.StatusForbidden, "Invalid form token. Reload the page and try again.")
		return
	}
	snap := s.Data.Current()
	if snap == nil {
		w.Header().Set("Retry-After", "30")
		auth.ErrorTitled(w, http.StatusServiceUnavailable, "Still loading", "The app is still loading the reports. Try again in a minute.")
		return
	}
	realAccess := data.Resolve(p.Caller(), s.GlobalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles)
	realAccess, _ = data.Narrow(realAccess, p.Caller(), snap.Groups, p.View)
	if !realAccess.Global {
		auth.Error(w, http.StatusForbidden, "Only global admins can preview another group's view.")
		return
	}
	group := strings.TrimSpace(r.PostFormValue("group"))
	if group != "" && !groupExists(snap.Groups, group) {
		auth.Error(w, http.StatusBadRequest, fmt.Sprintf("Unknown group %q.", group))
		return
	}
	if err := s.Auth.SetViewAs(w, r, p, group); err != nil {
		auth.Error(w, http.StatusInternalServerError, "Can't update preview mode.")
		return
	}
	dest := "/"
	if group == "" {
		dest = auth.SafeNext(r.PostFormValue("next"))
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

// fail writes an error: a page, or for the API a JSON object.
func (s *Server) fail(w http.ResponseWriter, api bool, code int, msg string) {
	if !api {
		auth.Error(w, code, msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// crumb is a breadcrumb; the last one has no link.
type crumb struct {
	Text string
	Href string
}

type page struct {
	Title string
	// Nav is the sidebar entry of the page.
	Nav string
	// Crumbs are shown only on deeper pages as a trail back to their parent (for example,
	// "Setups / dev"). Top-level pages leave Crumbs empty because the sidebar and H1 already
	// name the page.
	Crumbs []crumb
	View   string
	Views  []string
	Q      query
	Groups []string
	// AccountAdmin are what the admin sees as an account admin: "Name (ID)" or the ID for an
	// account, "ID/setup" for one setup.
	AccountAdmin []string
	// Self is a Bedrock user's own setup ID, for the scope chip.
	Self    string
	User    string
	UserARN string
	Roles   string
	CSRF    string
	Global  bool
	Result  result
	Error   string
	Updated string
	Loaded  string
	// LoadedShort is Loaded for the sidebar's "Updated" line: the time, and the day unless today.
	LoadedShort string
	// Stale says why the data is not updating, if it isn't.
	Stale       string
	Version     string
	Problems    []string
	Audit       *auditPage
	Dash        *dashboard
	Setup       *setupPage
	Access      *accessPage
	Setups      int
	NGroups     int
	NUsers      int
	SetupsTitle string
	GroupsTitle string
	UsersTitle  string
	// Attention is the top bar's Needs attention list, in the caller's scope.
	Attention []attention
	// Pickers are the report filters' values, from the caller's scope.
	Pickers struct{ Account, ID, Product, Region picker }
	// MonthOptions are the months with data, newest first; MonthCounts the months view's sizes.
	MonthOptions []string
	MonthCounts  []int
	// StatusOptions are the users view's status choices: value and label.
	StatusOptions [][2]string
	// Admin: the person may see admin pages; HasMe: they have My usage (a personal Bedrock role).
	Admin bool
	HasMe bool
	// MyUsage is the My usage page.
	MyUsage *mePage
	// Profile is Your profile.
	Profile *profilePage
	// Info is a neutral notice.
	Info string
	// NoAccess is the signed-in ARN on the no-access page.
	NoAccess *noAccessPage
	// Origin is the app's URL, for the web login commands.
	Origin string
	// Carry is the month the page's links carry (month.go); BackToCurrent links to the page
	// without it, when it isn't the current month. CarryMeta encodes all carried shared filters
	// for client-side dynamic links. FilterChips and ClearFilters power the active-filter bar.
	Carry         string
	CarryMeta     string
	BackToCurrent string
	FilterChips   []filterChip
	ClearFilters  string
	// ViewAsGroup is non-empty when a global admin is previewing a group admin's view.
	// RealGlobal is true when the signed-in caller's underlying access is global admin
	// (even while previewing a group), and AllGroups lists every group they can preview.
	ViewAsGroup string
	RealGlobal  bool
	AllGroups   []string
}

func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	p, v, ok := s.session(w, r)
	if !ok {
		return
	}
	if r.URL.Path == "/groups" && !v.Access.Global && len(v.Groups) == 0 {
		auth.Error(w, http.StatusForbidden, "Only global and group admins see the groups.")
		return
	}
	now := s.Now().UTC()
	vals := r.URL.Query()
	by := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "s")
	if r.URL.Path == "/spend" {
		by = vals.Get("by")
		if by == "" {
			by = "day"
		}
		if by != "day" && by != "month" {
			http.Error(w, fmt.Sprintf("by: use day or month, not %q", by), http.StatusBadRequest)
			return
		}
	}
	vals.Set("by", by)
	q, err := parseQuery(vals, now)
	q.names, q.own, q.csrf, q.viewerAccount = s.names(), v.Own(), p.CSRF, p.Caller().Account
	q.url = r.URL
	var res result
	if err == nil {
		res, err = build(v, q, now)
		if res.Month != "" {
			q.Month = res.Month
		}
		if res.DroppedScope {
			q.Accounts, q.IDs = nil, nil
		}
	}
	pg := s.page(p, v, q, now)
	pg.Pickers.Account, pg.Pickers.ID, pg.Pickers.Product, pg.Pickers.Region = pickers(v, q, s.names())
	pg.MonthOptions, pg.MonthCounts = dataMonths(v, now.Format("2006-01")), monthCounts(q.Months)
	pg.StatusOptions = statusOptions(q.Status)
	pg.Result = res
	if err != nil {
		if vals.Get("format") == "csv" {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pg.Error = err.Error()
		if pg.Result.Title == "" {
			pg.Result.Title = pg.Title
		}
		s.render(w, r, http.StatusBadRequest, "report.html", pg)
		return
	}
	if vals.Get("format") == "csv" {
		if q.By == "user" {
			http.Error(w, "the users view has no CSV: it lists users' emails", http.StatusBadRequest)
			return
		}
		writeCSV(w, "fleet-"+q.By+"-"+now.Format("2006-01-02")+".csv", pg.Result)
		return
	}
	s.render(w, r, http.StatusOK, "report.html", pg)
}

// notFound is the page, or for the API the JSON, of an unknown path.
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.fail(w, strings.HasPrefix(r.URL.Path, "/api/"), http.StatusNotFound, "There's no page at this address. It may have moved, or the link may be mistyped.")
}

// spendRedirect sends /days and /months to Spend over time, with the same query.
func spendRedirect(by string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v := r.URL.Query()
		v.Set("by", by)
		http.Redirect(w, r, "/spend?"+v.Encode(), http.StatusMovedPermanently)
	}
}

// SpendTabs are Spend over time's Day and Month switch, keeping the filters both have.
func (pg page) SpendTabs() []crumb {
	if pg.View != "day" && pg.View != "month" {
		return nil
	}
	var out []crumb
	for _, by := range []string{"day", "month"} {
		q := pg.Q
		q.By, q.Sort, q.Dir, q.Months = by, "", "", 6
		out = append(out, crumb{map[string]string{"day": "Day", "month": "Month"}[by], "/spend?" + q.values().Encode()})
	}
	return out
}

// viewPath is the page of a view.
func viewPath(view string) string {
	if view == "day" || view == "month" {
		return "/spend"
	}
	return "/" + view + "s"
}

// installed is how many setups the Setups page lists by default: not the uninstalled or moved
// ones from earlier months.
func installed(reports []fleet.Report, now time.Time) int {
	shown, _ := fleet.HideRemoved(reports, now.UTC().Format("2006-01"))
	return len(shown)
}

// navCounts computes the left-nav badge counts for Setups, Groups and Users under the active
// filters in q, along with "N of M in your scope" tooltips whenever a filter affecting that
// badge is active. Invalid filters (400 error pages) fall back to the unfiltered scope totals.
func navCounts(v *data.View, q query, now time.Time) (setups, nGroups, nUsers int, setupsTitle, groupsTitle, usersTitle string) {
	month := now.UTC().Format("2006-01")
	totalSetups := installed(v.Reports, now)
	totalGroups := len(v.Groups)
	totalUsers := len(fleet.ListUsers(v.Reports, "", nil).Users)

	scopeFiltered := q.Group != "" || len(q.Accounts) > 0 || len(q.IDs) > 0
	scopedReports, scopedGroups, err := scope(v, query{Group: q.Group, Accounts: q.Accounts, IDs: q.IDs})
	if err != nil {
		return totalSetups, totalGroups, totalUsers, "", "", ""
	}

	shown, _ := fleet.HideRemoved(scopedReports, month)
	if q.By == "setup" && q.Reporting != "" {
		stopped := stoppedCauses(fleet.StoppedUsage(shown, usageOf(v.Usage[month], shown), v.Own(), month, now))
		switch q.Reporting {
		case "stale":
			shown = slices.DeleteFunc(slices.Clone(shown), func(r fleet.Report) bool { return !fleet.Stale(r, now) })
		case "stopped":
			shown = slices.DeleteFunc(slices.Clone(shown), func(r fleet.Report) bool {
				return fleet.Stale(r, now) || stopped[fleet.Key(r.Account, r.ID)] == ""
			})
		}
	}
	setups = len(shown)
	if scopeFiltered || (q.By == "setup" && q.Reporting != "") {
		setupsTitle = fmt.Sprintf("%d of %d in your scope", setups, totalSetups)
	}

	if len(q.Accounts) > 0 || len(q.IDs) > 0 {
		for _, g := range scopedGroups {
			if len(g.Keep(scopedReports)) > 0 {
				nGroups++
			}
		}
	} else {
		nGroups = len(scopedGroups)
	}
	if scopeFiltered {
		groupsTitle = fmt.Sprintf("%d of %d in your scope", nGroups, totalGroups)
	}

	out := fleet.ListUsers(scopedReports, q.Product, nil)
	for _, u := range out.Users {
		if len(q.Status) > 0 && !slices.ContainsFunc(q.Status, func(s string) bool { return userIs(u.Person, s) }) {
			continue
		}
		nUsers++
	}
	if scopeFiltered || q.Product != "" || len(q.Status) > 0 {
		usersTitle = fmt.Sprintf("%d of %d in your scope", nUsers, totalUsers)
	}
	return setups, nGroups, nUsers, setupsTitle, groupsTitle, usersTitle
}

func (s *Server) page(p *auth.Principal, v *data.View, q query, now time.Time) page {
	nav := q.By
	if nav == "day" || nav == "month" {
		nav = "spend"
	}
	nSetups, nGroups, nUsers, setupsTitle, groupsTitle, usersTitle := navCounts(v, q, now)
	pg := page{Title: viewTitles[q.By], Nav: nav, View: q.By, Views: Views, Q: q, User: p.Display(), UserARN: p.ARN, Roles: v.Access.Roles(), CSRF: p.CSRF,
		Global: v.Access.Global, Admin: v.Access.Admin(), HasMe: v.Access.Self.Role != "", Self: v.Access.Self.Display(), Origin: s.Auth.Origin(), Problems: v.Problems,
		Setups: nSetups, NGroups: nGroups, NUsers: nUsers, SetupsTitle: setupsTitle, GroupsTitle: groupsTitle, UsersTitle: usersTitle, ViewAsGroup: p.ViewAsGroup}
	if snap := s.Data.Current(); snap != nil {
		base, _ := data.Narrow(data.Resolve(p.Caller(), s.GlobalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles), p.Caller(), snap.Groups, p.View)
		if v.Access.Global || base.Global {
			pg.RealGlobal = true
			for _, g := range snap.Groups {
				pg.AllGroups = append(pg.AllGroups, g.Name)
			}
		}
		if p.View.Kind == weblogin.ViewFleet && !v.Access.Global && len(v.Access.Groups) == 0 && len(v.Access.Accounts) > 0 {
			pg.Info = partialAccountNote(v.Access.Accounts, v.Reports, snap.Reports)
		}
	}
	for _, g := range v.Groups {
		pg.Groups = append(pg.Groups, g.Name)
	}
	if !v.Access.Global {
		names := s.names()
		for _, a := range v.Access.Accounts {
			if strings.Contains(a, "/") {
				pg.AccountAdmin = append(pg.AccountAdmin, a)
			} else {
				pg.AccountAdmin = append(pg.AccountAdmin, accountLabel(names, a))
			}
		}
		for _, sa := range v.Access.SetupAdmins {
			if !slices.Contains(pg.AccountAdmin, sa) {
				pg.AccountAdmin = append(pg.AccountAdmin, sa)
			}
		}
	}
	if !v.Updated.IsZero() {
		pg.Updated = v.Updated.UTC().Format("2006-01-02 15:04 UTC")
	}
	pg.Loaded = v.LoadedAt.UTC().Format("2006-01-02 15:04:05 UTC")
	pg.LoadedShort = v.LoadedAt.UTC().Format("2 Jan 15:04 UTC")
	if v.LoadedAt.UTC().Format(time.DateOnly) == now.UTC().Format(time.DateOnly) {
		pg.LoadedShort = v.LoadedAt.UTC().Format("15:04 UTC")
	}
	pg.Version = s.Version
	pg.Attention = attentionOf(v, now)
	switch {
	case s.Data.Err() != nil:
		pg.Stale = "The app can't read its database now: these are the reports as of " + pg.Loaded + "."
	case s.Ingest != nil && s.Ingest.Status().LastSyncError != "":
		pg.Stale = "The last sync of the reports bucket failed: newer reports may be missing."
	}
	return pg
}

// Notices are the page's notices, shown in one place under the filters: errors first, then the
// view's, then objects the app can't read. Hints aren't among them (Hints).
func (pg page) Notices() []notice {
	var out []notice
	for _, n := range pg.notices() {
		if n.Kind != "hint" {
			out = append(out, n)
		}
	}
	return out
}

// Hints are the page's muted lines about the month shown, above its notices.
func (pg page) Hints() []notice {
	var out []notice
	for _, n := range pg.notices() {
		if n.Kind == "hint" {
			out = append(out, n)
		}
	}
	return out
}

func (pg page) notices() []notice {
	var out []notice
	if pg.Error != "" {
		out = append(out, notice{Kind: "error", Text: pg.Error})
	}
	if pg.Info != "" {
		out = append(out, notice{Kind: "info", Text: pg.Info})
	}
	out = append(out, pg.Result.Notices...)
	if pg.Dash != nil {
		out = append(out, pg.Dash.Notices...)
	}
	if pg.Setup != nil {
		out = append(out, pg.Setup.Notices...)
	}
	if len(pg.Problems) > 0 {
		out = append(out, notice{Kind: "warn", Text: fmt.Sprintf("The app can't read %d objects in the bucket.", len(pg.Problems)), Details: pg.Problems})
	}
	return out
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, code int, name string, pg page) {
	now := s.Now()
	if pg.View == "group" {
		pg.Carry = ""
	} else {
		pg.Carry = carriedMonth(r.URL, now)
		if len(pg.MonthOptions) > 0 && pg.Carry != "" && !slices.Contains(pg.MonthOptions, pg.Carry) {
			pg.Carry = ""
		}
	}
	var carried url.Values
	if code < http.StatusBadRequest && pg.Error == "" {
		pg.BackToCurrent = backToCurrent(r.URL, pg.Carry, now)
		carried = carriedFilters(r.URL, &pg, now)
		pg.CarryMeta = carried.Encode()
		hasMonthPicker := pg.Dash != nil || pg.Setup != nil || pg.MyUsage != nil || slices.Contains(monthViews, pg.View)
		if pg.Dash != nil || (pg.View != "" && pg.View != "group") {
			idDisp := map[string]string{}
			for _, o := range pg.Pickers.ID.Options {
				idDisp[o.Value] = o.Label
			}
			pg.FilterChips, pg.ClearFilters = buildFilterChips(r.URL, carried, hasMonthPicker, s.names(), idDisp, now)
		}
	}
	// Render whole before writing, so that a failed page is a clean error, not half a page.
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, pg); err != nil {
		s.Log.Error("render", "template", name, "error", err)
		auth.Error(w, http.StatusInternalServerError, "The page could not be shown; the server log has the details.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(carryFilters(buf.Bytes(), carried))
}

// writeCSV writes the main table. A cell that a spreadsheet would read as a formula is quoted.
func writeCSV(w http.ResponseWriter, name string, res result) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	cw := csv.NewWriter(w)
	_ = cw.Write(res.CSVHeader)
	for _, row := range res.CSVRows {
		safe := make([]string, len(row))
		for i, c := range row {
			if c != "" && strings.ContainsRune("=+-@\t\r", rune(c[0])) && !isNumber(c) {
				c = "'" + c
			}
			safe[i] = c
		}
		_ = cw.Write(safe)
	}
	cw.Flush()
}

func isNumber(s string) bool {
	for i, r := range s {
		if (r < '0' || r > '9') && r != '.' && (i != 0 || r != '-') {
			return false
		}
	}
	return len(s) > 1 || s != "-"
}

func (s *Server) signedOut(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "signed-out.html", page{Title: "Signed out", Origin: s.Auth.Origin(), Version: s.Version})
}

// login is the sign-in page: people sign in from a terminal, with their AWS credentials.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Auth.Session(w, r); err == nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	s.render(w, r, http.StatusOK, "login.html", page{Title: "Sign in", Origin: s.Auth.Origin(), Version: s.Version})
}

// noAccessPage is who the person is signed in as, and the account their role is in.
type noAccessPage struct {
	ARN     string
	Account string
	// Personal is set for a personal role of a setup that doesn't report to this fleet.
	Personal bool
	// Reason is set when the caller has access in the fleet, but not for the session's narrowed view.
	Reason string
}

// noAccess is the page of a person signed in without access: who they are and how to get access.
func (s *Server) noAccess(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	c := p.Caller()
	var reason string
	if !p.View.Empty() {
		if snap := s.Data.Current(); snap != nil {
			base := data.Resolve(c, s.GlobalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles)
			_, reason = data.Narrow(base, c, snap.Groups, p.View)
		}
	}
	pg := page{Title: "No access", CSRF: p.CSRF, Origin: s.Auth.Origin(), Version: s.Version,
		NoAccess: &noAccessPage{ARN: c.ARN, Account: c.Account, Personal: strings.HasPrefix(c.Name, "bedrock-user-"), Reason: reason}}
	s.render(w, r, http.StatusForbidden, "noaccess.html", pg)
}

// Health is /healthz: the app answers while degraded, serving the last reports it loaded. It is
// public, so it holds no queue URL, account or error text: those are in the logs.
type Health struct {
	Status   string       `json:"status"`
	Version  string       `json:"version,omitempty"`
	Ingest   *IngestState `json:"ingest,omitempty"`
	DataAsOf time.Time    `json:"data_as_of,omitzero"`
	Updated  time.Time    `json:"updated,omitzero"`
	Errors   []string     `json:"errors,omitempty"`
}

// IngestState is the ingest part of Health.
type IngestState struct {
	Mode ingest.Mode `json:"mode"`
	// Fallback is true when the app pulls because its queue failed.
	Fallback     bool      `json:"fallback,omitempty"`
	Leader       bool      `json:"leader"`
	LastSync     time.Time `json:"last_sync,omitzero"`
	LastReceive  time.Time `json:"last_receive,omitzero"`
	NextQueueTry time.Time `json:"next_queue_try,omitzero"`
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	h := Health{Status: "ok", Version: s.Version}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		s.Log.Warn("health: database", "error", err)
		h.Errors = append(h.Errors, "database unreachable")
	}
	if s.Data.Err() != nil {
		h.Errors = append(h.Errors, "can't load the reports: serving the last ones loaded")
	}
	if snap := s.Data.Current(); snap != nil {
		h.DataAsOf, h.Updated = snap.LoadedAt, snap.Updated
	} else {
		h.Errors = append(h.Errors, "no reports loaded yet")
	}
	if s.Ingest != nil {
		st := s.Ingest.Status()
		h.Ingest = &IngestState{Mode: st.Mode, Fallback: st.Mode == ingest.ModePull && st.Queue != "", Leader: st.Leader,
			LastSync: st.LastSync, LastReceive: st.LastReceive, NextQueueTry: st.NextQueueTry}
		if st.LastSyncError != "" {
			h.Errors = append(h.Errors, "the last sync of the bucket failed")
		}
	}
	if len(h.Errors) > 0 {
		h.Status = "degraded"
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(h)
}

// ready is /readyz: ready once the first reports are loaded, and then while it serves them.
func (s *Server) ready(w http.ResponseWriter, _ *http.Request) {
	if s.Data.Current() == nil {
		http.Error(w, "loading", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

type mergedNames struct {
	gen   int64
	names map[string]string
}

// names are the account names to show: the account admin mappings' names, overridden by
// AccountNames. They are merged once per snapshot.
func (s *Server) names() map[string]string {
	snap := s.Data.Current()
	if snap == nil || len(snap.Accounts) == 0 {
		return s.AccountNames
	}
	if m := s.merged.Load(); m != nil && m.gen == snap.Generation {
		return m.names
	}
	out := map[string]string{}
	for _, a := range snap.Accounts {
		if a.Name != "" {
			out[a.Account] = a.Name
		}
	}
	maps.Copy(out, s.AccountNames)
	s.merged.Store(&mergedNames{gen: snap.Generation, names: out})
	return out
}
