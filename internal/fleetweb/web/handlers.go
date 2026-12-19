package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/auth"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	s.dashOut(w, r, false)
}

func (s *Server) dashboardAPI(w http.ResponseWriter, r *http.Request) {
	s.dashOut(w, r, true)
}

func (s *Server) dashOut(w http.ResponseWriter, r *http.Request, api bool) {
	p, v, ok := s.sessionFor(w, r, api)
	if !ok {
		return
	}
	now := s.Now().UTC()
	q, notes, err := parseDash(r.URL.Query(), now)
	q.url = r.URL
	if api && err == nil && len(notes) > 0 {
		err = errors.New(strings.Join(notes, " "))
	}
	var d dashboard
	if err == nil {
		d, err = buildDashboard(v, q, now)
		for _, m := range d.uncompared {
			notes = notInstead(notes, m)
		}
		for _, n := range notes {
			d.Notices = append(d.Notices, info(n))
		}
		for i := range d.Setups {
			d.Setups[i].AccountName = s.names()[d.Setups[i].Report.Account]
		}
	}
	if api {
		if err != nil {
			s.fail(w, true, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, d)
		return
	}
	if err != nil {
		d.Query = q
	}
	q = d.Query
	pg := s.page(p, v, query{By: "setup", Month: q.Month, Group: q.Group, Accounts: q.Accounts, IDs: q.IDs, Product: q.Product}, now)
	pg.Title, pg.Nav, pg.Dash = "Usage overview", "dashboard", &d
	pg.MonthOptions = dataMonths(v, now.Format("2006-01"))
	pg.Pickers.Account, pg.Pickers.ID, _, _ = pickers(v, query{By: "dashboard", Group: q.Group, Accounts: q.Accounts, IDs: q.IDs}, s.names())
	if q.Group != "" {
		for _, g := range v.Groups {
			if g.Name == q.Group {
				d.GroupInfo = buildGroupInfo(g, v.Reports, s.names(), v.Access.Global, p.Caller().Account)
				break
			}
		}
	}
	code := http.StatusOK
	if err != nil {
		pg.Error, code = err.Error(), http.StatusBadRequest
	}
	s.render(w, r, code, "dashboard.html", pg)
}

// accessGroup is a fleet group on the Access page.
type accessGroup struct {
	Name    string
	Members []string
	Readers []string
}

// accessPage is who may see what: the global admins' roles, each fleet group's readers, the
// account admins' roles (including default patterns), and each person's last sign-in.
type accessPage struct {
	GlobalRoles         []string
	Groups              []accessGroup
	DefaultAccountRoles []string
	Accounts            []fleet.AccountAdmin
	SetupAdmins         []accessSetupAdmin
	People              []store.AuditEvent
}

type accessSetupAdmin struct {
	Account   string
	ID        string
	DisplayID string
	Roles     []string
}

func (s *Server) access(w http.ResponseWriter, r *http.Request) {
	p, v, ok := s.session(w, r)
	if !ok {
		return
	}
	if !v.Access.Global {
		auth.Error(w, http.StatusForbidden, "Only global admins may see who has access.")
		return
	}
	now := s.Now().UTC()
	pg := s.page(p, v, query{By: "setup"}, now)
	pg.Title, pg.Nav = "Access", "access"
	a := &accessPage{GlobalRoles: s.GlobalRoles, DefaultAccountRoles: v.DefaultAccountRoles}
	for _, g := range v.Groups {
		a.Groups = append(a.Groups, accessGroup{Name: g.Name, Members: g.Members, Readers: g.Readers})
	}
	a.Accounts = v.Accounts
	for _, rep := range v.Reports {
		if len(rep.AdminRoles) == 0 {
			continue
		}
		a.SetupAdmins = append(a.SetupAdmins, accessSetupAdmin{
			Account:   rep.Account,
			ID:        rep.ID,
			DisplayID: rep.Display(),
			Roles:     rep.AdminRoles,
		})
	}
	if s.Store != nil {
		people, err := s.Store.LastSignIns(r.Context())
		if err != nil {
			pg.Error = "Can't read the audit log: " + err.Error()
		}
		a.People = people
	}
	pg.Access = a
	s.render(w, r, http.StatusOK, "access.html", pg)
}

// dollars is whole dollars with thousands separators: 12,345.
func dollars(v float64) string {
	return thousands(fmt.Sprintf("%.0f", math.Round(v)))
}

// money2 is dollars and cents with thousands separators: 12,345.67.
func money2(v float64) string {
	s := fmt.Sprintf("%.2f", v)
	i := strings.IndexByte(s, '.')
	return thousands(s[:i]) + s[i:]
}

func thousands(s string) string {
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// change is a change badge: its text and class; up is bad when upBad (spend).
func change(p *float64, upBad bool) map[string]string {
	if p == nil {
		return nil
	}
	v := *p
	text, class := "0%", "flat"
	switch {
	case v >= 1000:
		// From next to nothing: a percentage says nothing.
		text, class = "▲ >999%", "good"
		if upBad {
			class = "bad"
		}
	case v >= 0.5:
		text, class = "▲ "+fmt.Sprintf("%.0f%%", v), "good"
		if upBad {
			class = "bad"
		}
	case v <= -0.5:
		text, class = "▼ "+fmt.Sprintf("%.0f%%", -v), "bad"
		if upBad {
			class = "good"
		}
	}
	return map[string]string{"Text": text, "Class": class}
}

func (s *Server) funcs() template.FuncMap {
	return template.FuncMap{
		"title":     func(v string) string { return viewTitles[v] },
		"acct":      func(v string) string { return accountLabel(s.names(), v) },
		"principal": func(v string) principalDisplay { return formatPrincipal(v, true) },
		"list":      func(s ...string) []string { return s },
		"asset":     s.asset,
		"dollars":   dollars,
		"money":     money2,
		"stamp": func(v string) string {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				return t.UTC().Format("2 Jan 15:04 UTC")
			}
			return v
		},
		"short":      shortMonth,
		"unsplitWhy": func() string { return unsplitWhy },
		"lowerFirst": lowerFirst,
		"long":       longMonth,
		"change":     change,
		"deref": func(p *float64) float64 {
			if p == nil {
				return 0
			}
			return *p
		},
		"derefi": func(p *int) int {
			if p == nil {
				return 0
			}
			return *p
		},
		"pct":       func(v float64) string { return fmt.Sprintf("%.0f%%", v) },
		"pct1":      func(v float64) string { return fmt.Sprintf("%.1f%%", v) },
		"joinComma": func(s []string) string { return strings.Join(s, ", ") },
		"join":      func(s []string) string { return strings.Join(s, ",") },
		"noProduct": func(p string) string {
			return strings.TrimSpace(map[bool]string{true: fleet.NoProduct, false: p}[p == ""])
		},
		"has":    contains,
		"add":    func(a, b int) int { return a + b },
		"mul":    func(a, b int) int { return a * b },
		"mulf":   func(a float64, b int) float64 { return a * float64(b) },
		"pctOf":  func(a, b float64) float64 { return a / b * 100 },
		"min100": func(v float64) float64 { return min(v, 100) },
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		},
		// vs is the change of now against was, nil when was is nil or zero.
		"vs": func(now float64, was *float64) *float64 {
			if was == nil {
				return nil
			}
			return usage.Change(now, *was)
		},
		// diff is a change in a count, as a badge where up is good.
		"diff": func(now int, was *int) map[string]string {
			if was == nil {
				return nil
			}
			switch d := now - *was; {
			case d > 0:
				return map[string]string{"Text": fmt.Sprintf("▲ %d", d), "Class": "good"}
			case d < 0:
				return map[string]string{"Text": fmt.Sprintf("▼ %d", -d), "Class": "bad"}
			}
			return map[string]string{"Text": "no change", "Class": "flat"}
		},
		// days are the charts' tables' rows, newest first: the longest series' length, or the
		// forecast's last day.
		"days": func(ss []series, f *forecastLine) []int {
			n := 0
			for _, s := range ss {
				n = max(n, len(s.Daily))
			}
			if f != nil {
				n = max(n, f.ToDay)
			}
			out := make([]int, n)
			for i := range out {
				out[i] = n - i
			}
			return out
		},
		"atDay": func(v []*float64, day int) *float64 {
			if day >= 1 && day <= len(v) {
				return v[day-1]
			}
			return nil
		},
		"forecastOn": forecastOn,
		// newest is the indexes of n periods, newest first, for the tables of oldest-first data.
		"newest": func(n int) []int {
			out := make([]int, n)
			for i := range out {
				out[i] = n - 1 - i
			}
			return out
		},
		"newestMonths": func(ms []fleet.MonthUsage) []fleet.MonthUsage {
			out := slices.Clone(ms)
			slices.Reverse(out)
			return out
		},
		// monthNum is YYYY-MM as a number, for a table cell's sort value.
		"monthNum": func(m string) string { return strings.ReplaceAll(m, "-", "") },
		"at": func(v []*float64, i int) *float64 {
			if i < len(v) {
				return v[i]
			}
			return nil
		},
		"color": func(i int) string { return fmt.Sprintf("c%d", i%8) },
		"json": func(v any) (template.JS, error) {
			b, err := json.Marshal(v)
			return template.JS(b), err
		},
		"initials": func(u string) string {
			u = strings.TrimSpace(u)
			if u == "" {
				return "?"
			}
			name := strings.FieldsFunc(strings.Split(u, "@")[0], func(r rune) bool { return r == '.' || r == '_' || r == '-' || r == ' ' })
			out := ""
			for _, n := range name {
				out += strings.ToUpper(n[:1])
				if len(out) == 2 {
					break
				}
			}
			if out == "" {
				return strings.ToUpper(u[:1])
			}
			return out
		},
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
