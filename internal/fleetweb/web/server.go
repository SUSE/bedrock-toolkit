// Package web serves the fleet web app's pages: the views of fleet report, scoped to the signed-in
// admin, as HTML and CSV, and the health endpoints.
package web

import (
	"context"
	"embed"
	"encoding/csv"
	"encoding/json"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/auth"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/ingest"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
)

//go:embed templates/*.html static/*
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
		AuditLog(ctx context.Context, limit int) ([]store.AuditEvent, error)
	}
	// GlobalIdP are the IdP groups of the global admins.
	GlobalIdP []string
	Version   string
	Now       func() time.Time
	Log       *slog.Logger

	tmpl *template.Template
}

// Handler returns the app's routes, with the security headers.
func (s *Server) Handler() http.Handler {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
	s.tmpl = template.Must(template.New("").Funcs(template.FuncMap{
		"title": func(v string) string { return viewTitles[v] },
		"list":  func(s ...string) []string { return s },
	}).ParseFS(assets, "templates/*.html"))
	mux := http.NewServeMux()
	s.Auth.Routes(mux)
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /signed-out", s.signedOut)
	mux.HandleFunc("GET /audit", s.audit)
	mux.HandleFunc("GET /{$}", s.report)
	for _, v := range Views {
		if v != "setup" {
			mux.HandleFunc("GET /"+v+"s", s.report)
		}
	}
	return headers(mux)
}

func headers(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "same-origin")
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			hd.Set("Strict-Transport-Security", "max-age=31536000")
		}
		h.ServeHTTP(w, r)
	})
}

// session is the signed-in admin and what they may see, or an error page already written.
func (s *Server) session(w http.ResponseWriter, r *http.Request) (*auth.Principal, *data.View, bool) {
	p, ok := s.Auth.Principal(r)
	if !ok {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return nil, nil, false
	}
	snap := s.Data.Current()
	if snap == nil {
		auth.Error(w, http.StatusServiceUnavailable, "The app is still loading the reports. Try again in a minute.")
		return nil, nil, false
	}
	access := data.Resolve(p.Groups, s.GlobalIdP, snap.Groups)
	if !access.Any() {
		auth.Error(w, http.StatusForbidden, "You are signed in as "+p.Display()+", but none of your groups may see any fleet group now.")
		return nil, nil, false
	}
	return p, snap.For(access), true
}

type page struct {
	Title    string
	View     string
	Views    []string
	Q        query
	Groups   []string
	User     string
	Roles    string
	CSRF     string
	Global   bool
	Result   result
	Error    string
	CSV      string
	Updated  string
	Loaded   string
	Stale    string
	Problems []string
	Audit    []store.AuditEvent
}

func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	p, v, ok := s.session(w, r)
	if !ok {
		return
	}
	now := s.Now().UTC()
	vals := r.URL.Query()
	by := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "s")
	if by == "" {
		by = "setup"
	}
	vals.Set("by", by)
	q, err := parseQuery(vals, now)
	pg := s.page(p, v, q, now)
	if err == nil {
		pg.Result, err = build(v, q, now)
	}
	if err != nil {
		if vals.Get("format") == "csv" {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pg.Error = err.Error()
		s.render(w, http.StatusBadRequest, "report.html", pg)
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
	s.render(w, http.StatusOK, "report.html", pg)
}

func (s *Server) page(p *auth.Principal, v *data.View, q query, now time.Time) page {
	pg := page{Title: viewTitles[q.By], View: q.By, Views: Views, Q: q, User: p.Display(), Roles: v.Access.Roles(), CSRF: p.CSRF,
		Global: v.Access.Global, Problems: v.Problems}
	for _, g := range v.Groups {
		pg.Groups = append(pg.Groups, g.Name)
	}
	if q.By != "user" {
		csvq := q.values()
		csvq.Del("by")
		csvq.Set("format", "csv")
		path := "/"
		if q.By != "setup" {
			path += q.By + "s"
		}
		pg.CSV = path + "?" + csvq.Encode()
	}
	if !v.Updated.IsZero() {
		pg.Updated = v.Updated.UTC().Format("2006-01-02 15:04 UTC")
	}
	pg.Loaded = v.LoadedAt.UTC().Format("2006-01-02 15:04:05 UTC")
	if s.Data.Err() != nil {
		pg.Stale = "The app can't read its database now: these are the reports as of " + pg.Loaded + "."
	}
	return pg
}

func (s *Server) render(w http.ResponseWriter, code int, name string, pg page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if err := s.tmpl.ExecuteTemplate(w, name, pg); err != nil {
		s.Log.Error("render", "template", name, "error", err)
	}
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

func (s *Server) audit(w http.ResponseWriter, r *http.Request) {
	p, v, ok := s.session(w, r)
	if !ok {
		return
	}
	if !v.Access.Global {
		auth.Error(w, http.StatusForbidden, "Only global admins may see the audit log.")
		return
	}
	now := s.Now().UTC()
	pg := s.page(p, v, query{By: "audit", Months: 6, Sort: "spend"}, now)
	pg.Title, pg.CSV = "Sign-ins", ""
	events, err := s.Store.AuditLog(r.Context(), 200)
	if err != nil {
		pg.Error = "Can't read the audit log: " + err.Error()
	}
	pg.Audit = events
	s.render(w, http.StatusOK, "audit.html", pg)
}

func (s *Server) signedOut(w http.ResponseWriter, _ *http.Request) {
	s.render(w, http.StatusOK, "signed-out.html", page{Title: "Signed out"})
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
