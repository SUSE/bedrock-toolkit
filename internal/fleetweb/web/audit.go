package web

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/auth"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
)

// auditPageSize is the sign-ins on one page of the audit log.
const auditPageSize = 100

// auditPeopleSelect is the most people the Person filter lists in a select; more get a datalist.
const auditPeopleSelect = 50

// auditRoles are the Role filter's choices: value and label.
var auditRoles = [][2]string{{"global", "Global admin"}, {"group", "Group admin"}, {"account", "Account admin"}, {"user", "Bedrock user"}, {"none", "No role"}}

// auditPage is the audit log: its filters, their choices, one page of events and the links
// to the pages around it.
type auditPage struct {
	Event, Role, Person, From, To string
	Events, People                []string
	Roles                         [][2]string
	// Datalist: too many people for a select.
	Datalist bool
	Rows     []auditRow
	// First and Last are the row numbers shown; Prev and Next the other pages' links.
	First, Last int
	Prev, Next  string
	// Retention is how long events are kept, for the sub-line.
	Retention string
	Filtered  bool
}

// auditRow is an event with the address to show: the resolved client IP, or for events
// stored before it was, the host of the raw address.
type auditRow struct {
	store.AuditEvent
	From string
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
	pg.Title, pg.Nav = "Sign-ins", "audit"
	pg.Crumbs = []crumb{{"Fleet", "/"}, {"Sign-ins", ""}}
	a := &auditPage{Roles: auditRoles, Retention: retention(s.AuditRetention)}
	pg.Audit = a
	events, people, err := s.Store.AuditOptions(r.Context())
	if err != nil {
		pg.Error = "Can't read the audit log: " + err.Error()
		s.render(w, r, http.StatusOK, "audit.html", pg)
		return
	}
	a.Events, a.People, a.Datalist = events, people, len(people) > auditPeopleSelect
	f, n, err := auditFilter(r.URL.Query(), a)
	if err != nil {
		pg.Error = err.Error()
		s.render(w, r, http.StatusBadRequest, "audit.html", pg)
		return
	}
	// One more than a page, to know whether there's a next one.
	f.Offset, f.Limit = (n-1)*auditPageSize, auditPageSize+1
	log, err := s.Store.AuditLog(r.Context(), f)
	if err != nil {
		pg.Error = "Can't read the audit log: " + err.Error()
	}
	more := len(log) > auditPageSize
	if more {
		log = log[:auditPageSize]
	}
	for _, e := range log {
		a.Rows = append(a.Rows, auditRow{AuditEvent: e, From: fromOf(e)})
	}
	if len(log) > 0 {
		a.First, a.Last = f.Offset+1, f.Offset+len(log)
	}
	link := func(n int) string {
		q := url.Values{}
		for k, v := range map[string]string{"event": a.Event, "role": a.Role, "person": a.Person, "from": a.From, "to": a.To} {
			if v != "" {
				q.Set(k, v)
			}
		}
		if n > 1 {
			q.Set("page", strconv.Itoa(n))
		}
		if len(q) == 0 {
			return "/audit"
		}
		return "/audit?" + q.Encode()
	}
	if n > 1 {
		a.Prev = link(n - 1)
	}
	if more {
		a.Next = link(n + 1)
	}
	s.render(w, r, http.StatusOK, "audit.html", pg)
}

// auditFilter reads the audit log's filters and page number from the URL, checking each one,
// and keeps them on the page for its form.
func auditFilter(vals url.Values, a *auditPage) (store.AuditFilter, int, error) {
	var f store.AuditFilter
	a.Event, a.Role, a.Person, a.From, a.To = vals.Get("event"), vals.Get("role"), vals.Get("person"), vals.Get("from"), vals.Get("to")
	a.Filtered = a.Event != "" || a.Role != "" || a.Person != "" || a.From != "" || a.To != ""
	if a.Event != "" && !slices.Contains(a.Events, a.Event) {
		return f, 0, fmt.Errorf("event: no %q events in the log", a.Event)
	}
	if a.Role != "" && !slices.ContainsFunc(auditRoles, func(r [2]string) bool { return r[0] == a.Role }) {
		return f, 0, fmt.Errorf("role: use global, group, account, user or none, not %q", a.Role)
	}
	f.Event, f.Role, f.Email = a.Event, a.Role, a.Person
	day := func(name, v string) (time.Time, error) {
		if v == "" {
			return time.Time{}, nil
		}
		t, err := time.Parse(time.DateOnly, v)
		if err != nil {
			return t, fmt.Errorf("%s: use a date such as 2026-05-01, not %q", name, v)
		}
		return t, nil
	}
	var err error
	if f.From, err = day("from", a.From); err != nil {
		return f, 0, err
	}
	if f.To, err = day("to", a.To); err != nil {
		return f, 0, err
	}
	if !f.To.IsZero() {
		// To is the last day shown, so the filter ends at the start of the next one.
		f.To = f.To.AddDate(0, 0, 1)
	}
	if !f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To) {
		return f, 0, fmt.Errorf("from %s is after to %s", a.From, a.To)
	}
	n := 1
	if v := vals.Get("page"); v != "" {
		if n, err = strconv.Atoi(v); err != nil || n < 1 || n > 1_000_000 {
			return f, 0, fmt.Errorf("page: use a page number, not %q", v)
		}
	}
	return f, n, nil
}

// fromOf is the address to show for an event: its client IP, or the host of the raw address
// for events stored before the IP was.
func fromOf(e store.AuditEvent) string {
	if e.IP != "" {
		return e.IP
	}
	if h, _, err := net.SplitHostPort(e.Remote); err == nil {
		return h
	}
	return e.Remote
}

// retention describes how long sign-ins are kept.
func retention(d time.Duration) string {
	switch {
	case d <= 0:
		return "Kept forever"
	case d%(24*time.Hour) == 0:
		days := int(d / (24 * time.Hour))
		if days == 1 {
			return "Kept for 1 day"
		}
		return fmt.Sprintf("Kept for %d days", days)
	default:
		return "Kept for " + d.String()
	}
}
