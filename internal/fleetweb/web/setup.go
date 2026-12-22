package web

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// userView is a user of the setup page.
type userView struct {
	fleet.UserRow
	Status status `json:"status"`
	// LimitPercent is the share of their limit spent; nil without a limit.
	LimitPercent *float64 `json:"limit_percent,omitempty"`
	// CustomLimit is true when the user's monthly limit differs from the setup's default.
	CustomLimit bool `json:"custom_limit,omitempty"`
}

// setting is a line of the setup's configuration.
type setting struct {
	Label         string   `json:"label"`
	Value         string   `json:"value,omitempty"`
	Codes         []string `json:"codes,omitempty"`
	Baseline      []string `json:"baseline,omitempty"`
	BaselineEmpty string   `json:"baseline_empty,omitempty"`
}

// appliedByView is one row in the setup page's "Last applied by" table (global and group admins only).
type appliedByView struct {
	Identity  string           `json:"identity"`
	Role      principalDisplay `json:"-"`
	ARN       string           `json:"arn"`
	Account   string           `json:"account"`
	AppliedAt time.Time        `json:"applied_at"`
	Ago       string           `json:"-"`
	Version   string           `json:"version,omitempty"`
}

// setupCharts is the daily spend chart on a setup's page.
type setupCharts struct {
	Series   []series      `json:"series"`
	Forecast *forecastLine `json:"forecast,omitempty"`
}

// HasSpend reports whether any day in any series has positive spend.
func (c setupCharts) HasSpend() bool { return seriesHasSpend(c.Series) }

// setupPage is the setup page and /api/setups/{account}/{id}.
type setupPage struct {
	Detail fleet.SetupDetail `json:"detail"`
	// CompareAuto is true when the compare month is the default one.
	CompareAuto bool `json:"-"`
	// AccountName is the account's configured name.
	AccountName string                `json:"account_name,omitempty"`
	Groups      []string              `json:"groups,omitempty"`
	Status      status                `json:"status"`
	Charts      setupCharts           `json:"charts"`
	Regions     []breakRow            `json:"regions"`
	Models      []breakRow            `json:"models"`
	Products    []breakRow            `json:"products"`
	Users       []userView            `json:"users"`
	Config      []setting             `json:"config"`
	ConfigYAML  *fleet.ConfigSnapshot `json:"config_yaml,omitempty"`
	AppliedBy   []appliedByView       `json:"applied_by,omitempty"`
	// NoRegion is the onboarded users without a region this month: no calls yet, or a report from
	// apply, which doesn't read the cost export.
	NoRegion int `json:"no_region"`
	// RegionsUnsplit and ModelsUnsplit are set when the setup's spend isn't split by region called
	// from or by model: the cards say so rather than show one unknown row.
	RegionsUnsplit bool `json:"regions_unsplit,omitempty"`
	ModelsUnsplit  bool `json:"models_unsplit,omitempty"`
	// Active is the users who spent at least $0.01 in the month.
	Active int `json:"active_users"`

	// Notices go in the page's notices, under the filters.
	Notices []notice `json:"-"`
}

func userStatus(u fleet.UserRow) status {
	switch {
	case u.Paused:
		return status{"paused", "bad"}
	case u.LimitUSD > 0 && u.SpendUSD >= u.LimitUSD*fleet.NearLimitPercent/100:
		return status{"near limit", "warn"}
	case !u.SetUp:
		return status{"not set up", "muted"}
	case u.SpendUSD > 0 || len(u.Regions) > 0:
		return status{"active", "good"}
	}
	return status{"no calls yet", "muted"}
}

func percents(ps []int) string {
	var s []string
	for _, p := range ps {
		s = append(s, fmt.Sprintf("%d%%", p))
	}
	return cmp.Or(strings.Join(s, ", "), "none")
}

func configOf(r fleet.Report, readers []string) []setting {
	models := setting{Label: "Models", Codes: r.Models}
	if len(r.Models) == 0 {
		models.Value = "any allowed model"
	}
	if len(r.BaselineModels) > 0 {
		models.Baseline = r.BaselineModels
	} else {
		models.BaselineEmpty = "not reported"
	}
	emails := "off: the report has counts only"
	// Released versions send include_emails only when it's true; without it, the users tell.
	if (r.IncludeEmails == nil && len(r.People) > 0) || (r.IncludeEmails != nil && *r.IncludeEmails) {
		emails = "on"
	}
	source := r.Source
	switch r.Source {
	case "lambda":
		source = "daily report"
	case "apply":
		source = "apply"
	}
	limit := "none"
	if r.Defaults.LimitUSD > 0 {
		limit = fmt.Sprintf("$%s per user per month", money2(r.Defaults.LimitUSD))
	}
	out := []setting{
		{Label: "Setup ID", Codes: []string{r.Display()}},
	}
	if r.Display() != r.ID {
		out = append(out, setting{Label: "AWS resource ID", Codes: []string{r.ID}})
	}
	out = append(out,
		setting{Label: "Account", Value: r.Account},
		setting{Label: "Region", Value: r.Region},
		setting{Label: "Version", Value: r.Version},
		setting{Label: "Default product", Value: cmp.Or(r.Product, fleet.NoProduct)},
		models,
		setting{Label: "Monthly limit", Value: limit},
		setting{Label: "Alerts at", Value: percents(r.Defaults.AlertAtPercent)},
		setting{Label: "Pause at", Value: fmt.Sprintf("%d%%", r.Defaults.PauseAtPercent)},
		setting{Label: "Web search", Value: map[bool]string{true: "on", false: "off"}[r.WebSearch]},
		setting{Label: "Include emails", Value: emails},
		setting{Label: "Data retention", Value: retentionText(r.DataRetention)},
	)
	switch {
	case len(readers) > 0:
		out = append(out, setting{Label: "Cost export", Value: "read by " + strings.Join(readers, ", ")})
	case r.SharedWith != "":
		out = append(out, setting{Label: "Cost export", Value: "shared with " + r.SharedWith})
	}
	return append(out,
		setting{Label: "Status", Value: r.Status},
		setting{Label: "Last report", Value: r.ReportedAt.UTC().Format("2006-01-02 15:04 UTC") + " from " + source},
	)
}

// exportReaders returns the sorted list of other setups in the same account reading r's cost
// export, combining r.ExportReaders (sent by apply) with active in-scope reports whose SharedWith
// names r.
func exportReaders(r fleet.Report, reports []fleet.Report) []string {
	want := config.CanonicalID(r.ID)
	byCanon := map[string]string{}
	for _, id := range r.ExportReaders {
		if c := config.CanonicalID(id); c != "" && c != want {
			byCanon[c] = id
		}
	}
	for _, o := range reports {
		if o.Account != r.Account || o.Status != fleet.StatusActive || config.CanonicalID(o.ID) == want {
			continue
		}
		if config.CanonicalID(o.SharedWith) == want {
			byCanon[config.CanonicalID(o.ID)] = o.Display()
		}
	}
	if len(byCanon) == 0 {
		return nil
	}
	out := make([]string, 0, len(byCanon))
	for _, id := range byCanon {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// findSetup is the setup account/id among those the admin may see. Accepts either display or canonical id.
func findSetup(v *data.View, account, id string) (fleet.Report, bool) {
	want := config.CanonicalID(id)
	i := slices.IndexFunc(v.Reports, func(r fleet.Report) bool { return r.Account == account && config.CanonicalID(r.ID) == want })
	if i < 0 {
		return fleet.Report{}, false
	}
	return v.Reports[i], true
}

// buildSetup makes the page of setup r for the month and compare month of q.
func buildSetup(v *data.View, r fleet.Report, q dashQuery, now time.Time) setupPage {
	k := fleet.Key(r.Account, r.ID)
	compare := q.CompareTo()
	cur, prev := v.Usage[q.Month][k], v.Usage[compare][k]
	var in map[string]*usage.FleetUsage
	if cur != nil {
		in = map[string]*usage.FleetUsage{k: cur}
	}
	var stopped fleet.Stopped
	if st := fleet.StoppedUsage([]fleet.Report{r}, in, v.Own(), q.Month, now); len(st) > 0 {
		stopped = st[0]
	}
	p := setupPage{Detail: fleet.Detail(r, cur, prev, q.Month, compare, now), Groups: groupsOf(v.Groups, r.Account, r.ID),
		Status: setupStatus(r, now, stopped.Cause), Regions: []breakRow{}, Models: []breakRow{}, Products: []breakRow{}, Users: []userView{}}
	one := func(u *usage.FleetUsage) map[string]*usage.FleetUsage {
		if u == nil {
			return nil
		}
		return map[string]*usage.FleetUsage{k: u}
	}
	main := monthSeries(one(cur), q.Month, fleet.Pick{}, now)
	if p.Detail.Stats.StoppedCause != "" {
		// After its export stopped (or when no export was written for the month), spend is unknown, not $0.
		last := ""
		if len(p.Detail.Stats.StoppedAt) >= len("2006-01-02") {
			last = p.Detail.Stats.StoppedAt[:len("2006-01-02")]
		}
		for i := range main.Daily {
			if last == "" || fmt.Sprintf("%s-%02d", q.Month, i+1) > last {
				main.Daily[i], main.Cumul[i] = nil, nil
			}
		}
	}
	p.Charts.Series = append(p.Charts.Series, main)
	if compare != "" {
		p.Charts.Series = append(p.Charts.Series, monthSeries(one(prev), compare, fleet.Pick{}, now))
	}
	p.Charts.Forecast = forecastOf(main, q.Month, p.Detail.Stats.ForecastUSD, now)
	through := fleet.Through(one(prev), fleet.CompareDay(q.Month, now))
	p.Regions = breakRows(p.Detail.Regions, fleet.UsageByRegion(through, ""), compare != "")
	p.Models = breakRows(p.Detail.Models, fleet.UsageByModel(through, ""), compare != "")
	if onlyUnknown(p.Detail.Regions, "region") {
		p.Regions, p.RegionsUnsplit = nil, true
	}
	if onlyUnknown(p.Detail.Models, "model") {
		p.Models, p.ModelsUnsplit = nil, true
	}
	var ps, pp []fleet.SliceUsage
	for _, x := range p.Detail.Products {
		ps = append(ps, fleet.SliceUsage{Key: x.Product, ActiveUsers: x.ActiveUsers, TrackedUSD: x.TrackedUSD})
	}
	for _, x := range fleet.UsageByProduct(through, fleet.Pick{}) {
		pp = append(pp, fleet.SliceUsage{Key: x.Product, TrackedUSD: x.TrackedUSD})
	}
	p.Products = breakRows(ps, pp, compare != "")
	for _, u := range p.Detail.Users {
		uv := userView{UserRow: u, Status: userStatus(u)}
		if u.LimitUSD > 0 {
			pct := float64(int(u.SpendUSD/u.LimitUSD*100 + 0.5))
			uv.LimitPercent = &pct
			if r.Defaults.LimitUSD > 0 && math.Abs(u.LimitUSD-r.Defaults.LimitUSD) >= 0.005 {
				uv.CustomLimit = true
			}
		}
		if len(u.Regions) == 0 {
			p.NoRegion++
		}
		p.Users = append(p.Users, uv)
	}
	slices.SortStableFunc(p.Users, func(a, b userView) int {
		return cmp.Or(cmp.Compare(b.SpendUSD, a.SpendUSD), cmp.Compare(a.Email, b.Email))
	})
	if n, _, ok := fleet.Active(cur, q.Month); ok {
		p.Active = n
	}
	p.Config = configOf(r, exportReaders(r, v.Reports))
	if v.Access.Global && r.Config != nil {
		p.ConfigYAML = r.Config
	}
	for _, ap := range r.AppliedBy {
		pd := formatPrincipal(ap.ARN, false)
		pd.ARN = ap.ARN
		p.AppliedBy = append(p.AppliedBy, appliedByView{
			Identity:  ap.Identity,
			Role:      pd,
			ARN:       ap.ARN,
			Account:   arnAccount(ap.ARN),
			AppliedAt: ap.AppliedAt,
			Ago:       ago(now, ap.AppliedAt),
			Version:   ap.Version,
		})
	}
	if p.NoRegion > 0 {
		apply := ""
		if r.Source == "apply" {
			apply = ", or a report from apply,"
		}
		p.Notices = append(p.Notices, info(fmt.Sprintf("%d users with no calls this month%s have no region yet: Where users call from leaves them out.", p.NoRegion, apply)))
	}
	if why := fleet.StoppedWhy(r, stopped.Cause, stopped.Since); why != "" {
		p.Notices = append(p.Notices, warn("Its daily usage stopped, so its spend after that is missing here: "+why+"."))
	}
	if p.Detail.NotListed != "" {
		p.Notices = append(p.Notices, warn("Its users aren't listed: "+p.Detail.NotListed+"."))
	}
	return p
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	s.setupOut(w, r, false)
}

func (s *Server) setupAPI(w http.ResponseWriter, r *http.Request) {
	s.setupOut(w, r, true)
}

func (s *Server) setupOut(w http.ResponseWriter, r *http.Request, api bool) {
	p, v, ok := s.sessionFor(w, r, api)
	if !ok {
		return
	}
	if !api && r.URL.Query().Has("tab") {
		q := r.URL.Query()
		tab := strings.ToLower(strings.TrimSpace(q.Get("tab")))
		q.Del("tab")
		target := r.URL.Path
		if enc := q.Encode(); enc != "" {
			target += "?" + enc
		}
		switch tab {
		case "overview", "users":
			target += "#" + tab
		case "config", "configuration":
			target += "#config"
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}
	now := s.Now().UTC()
	q, notes, err := parseDash(r.URL.Query(), now)
	q.url = r.URL
	if api && err == nil && len(notes) > 0 {
		err = errors.New(strings.Join(notes, " "))
	}
	account, id := r.PathValue("account"), r.PathValue("id")
	rep, found := findSetup(v, account, id)
	switch {
	case err != nil:
		s.fail(w, api, http.StatusBadRequest, err.Error())
		return
	case !found:
		s.fail(w, api, http.StatusNotFound, fmt.Sprintf("No setup %s/%s among those you may see.", account, id))
		return
	}
	cm := now.UTC().Format("2006-01")
	avail := dataMonths(v, cm)
	var settled *notice
	if q.MonthAuto && rep.Status == fleet.StatusActive {
		if m, n := settleMonth(v.Usage, []fleet.Report{rep}, cm, func(m string) string { return withParam(r.URL, "month", m) }); n != nil {
			q.Month, settled = m, n
			if q.CompareAuto {
				q.Compare = []string{prevMonth(m)}
			}
		}
	} else if !q.MonthAuto {
		if m, note := fallbackMonth(q.Month, avail, cm, hasMonthData(v, cm)); note != "" {
			n := info(note)
			q.Month, settled = m, &n
			if q.CompareAuto {
				if p := prevMonth(m); checkMonth("compare", p, cm) == nil {
					q.Compare = []string{p}
				} else {
					q.Compare = nil
				}
			} else {
				q.Compare = slices.DeleteFunc(slices.Clone(q.Compare), func(c string) bool { return c == m })
			}
		}
	}
	// A month the setup sent no usage for isn't a $0 month: it has nothing to compare with.
	if c := q.CompareTo(); c != "" && v.Usage[c][fleet.Key(rep.Account, rep.ID)] == nil {
		if !q.CompareAuto {
			notes = append(notes, fmt.Sprintf("Not compared with %s: this setup sent no usage for it (not installed yet, or reporting was off).", longMonth(c)))
		}
		q.Compare = nil
	}
	sp := buildSetup(v, rep, q, now)
	sp.CompareAuto = q.CompareAuto
	if settled != nil {
		sp.Notices = append([]notice{*settled}, sp.Notices...)
	}
	for _, n := range notes {
		sp.Notices = append(sp.Notices, info(n))
	}
	if sp.AccountName = s.names()[rep.Account]; sp.AccountName != "" {
		for i := range sp.Config {
			if sp.Config[i].Label == "Account" {
				sp.Config[i].Value = accountLabel(s.names(), rep.Account)
			}
		}
	}
	if api {
		writeJSON(w, sp)
		return
	}
	pg := s.page(p, v, query{By: "setup"}, now)
	pg.Title, pg.Nav, pg.Setup, pg.Dash = rep.Display(), "setup", &sp, &dashboard{Query: q}
	pg.MonthOptions = avail
	pg.Crumbs = []crumb{{"Setups", "/setups"}, {rep.Display(), ""}}
	s.render(w, r, http.StatusOK, "setup.html", pg)
}

// retentionText is a report's data retention setting; reports from versions before it say nothing.
func retentionText(v string) string {
	return cmp.Or(v, "unknown (bedrock-admin before data_retention)")
}
