package web

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// maxCompare is how many months the dashboard's chart compares the month with.
const maxCompare = 12

// dashQuery is the dashboard's filters.
type dashQuery struct {
	Month string `json:"month"`
	// Compare are the months to compare with: the first one for the cards and the breakdowns, all of
	// them as lines on the chart. Empty for none.
	Compare    []string `json:"compare"`
	Group      string   `json:"group,omitempty"`
	Accounts   []string `json:"account,omitempty"`
	IDs        []string `json:"id,omitempty"`
	Product    string   `json:"product,omitempty"`
	CallRegion string   `json:"call_region,omitempty"`
	// CompareAuto is true when Compare is the default, the month before, rather than chosen.
	CompareAuto bool `json:"-"`
	// MonthAuto is true when Month is the default rather than chosen.
	MonthAuto bool `json:"-"`
	// url is the request's, for the link to the current month.
	url *url.URL
}

func (q dashQuery) pick() fleet.Pick { return fleet.Pick{Product: q.Product, CallRegion: q.CallRegion} }

// CompareTo is the month the cards and breakdowns compare with; "" for none.
func (q dashQuery) CompareTo() string {
	if len(q.Compare) == 0 {
		return ""
	}
	return q.Compare[0]
}

// notInstead is notes without "Compared with m instead.": the month parseDash fell back to, which
// had no usage to compare with.
func notInstead(notes []string, m string) []string {
	out := make([]string, 0, len(notes))
	for _, n := range notes {
		out = append(out, strings.Replace(n, fmt.Sprintf(" Compared with %s instead.", longMonth(m)), "", 1))
	}
	return out
}

var regionRE = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// checkMonth checks a month of the filters: not in the future, nor older than the app keeps.
func checkMonth(name, m, cur string) error {
	if !monthRE.MatchString(m) {
		return fmt.Errorf("%s: use YYYY-MM", name)
	}
	if m > cur {
		return fmt.Errorf("%s: not in the future", name)
	}
	if oldest := fleet.LastMonths(cur, data.Months)[0]; m < oldest {
		return fmt.Errorf("%s: the app keeps usage from %s on", name, oldest)
	}
	return nil
}

func prevMonth(month string) string {
	t, _ := time.Parse("2006-01", month)
	return t.AddDate(0, -1, 0).Format("2006-01")
}

// parseDash reads and checks the dashboard's filters. Compare defaults to the month before; "none"
// compares with nothing. Filters it can't use are dropped rather than failing the page: notes says
// what was dropped and what is shown instead, for people.
func parseDash(q url.Values, now time.Time) (d dashQuery, notes []string, err error) {
	cur := now.UTC().Format("2006-01")
	rawIDs := list(q, "id")
	ids := make([]string, len(rawIDs))
	for i, id := range rawIDs {
		ids[i] = config.CanonicalID(id)
	}
	d = dashQuery{Month: cmp.Or(q.Get("month"), cur), Group: q.Get("group"), Product: strings.TrimSpace(q.Get("product")),
		CallRegion: strings.TrimSpace(q.Get("call_region")), MonthAuto: q.Get("month") == "",
		Accounts: list(q, "account"), IDs: ids}
	if err := checkMonth("month", d.Month, cur); err != nil {
		notes = append(notes, fmt.Sprintf("Can't show month %q (%s), so this is %s.", d.Month, monthWhy(err), longMonth(cur)))
		d.Month = cur
	}
	c := list(q, "compare")
	if !slices.Contains(c, "none") { // "none" is Compare to: Nothing
		var keep []string
		for _, m := range c {
			switch err := checkMonth("compare", m, cur); {
			case err != nil:
				notes = append(notes, fmt.Sprintf("Not compared with %q: %s.", m, monthWhy(err)))
			case m == d.Month:
				notes = append(notes, fmt.Sprintf("%s can't be compared with itself.", longMonth(m)))
			case len(keep) == maxCompare:
				notes = append(notes, fmt.Sprintf("Compared with the first %d months only.", maxCompare))
			default:
				keep = append(keep, m)
			}
		}
		if len(c) == 0 || len(keep) == 0 {
			if p := prevMonth(d.Month); checkMonth("compare", p, cur) == nil {
				keep, d.CompareAuto = []string{p}, true
				if len(c) > 0 {
					notes[len(notes)-1] += fmt.Sprintf(" Compared with %s instead.", longMonth(p))
				}
			}
		}
		d.Compare = keep
	}
	if d.Group != "" {
		if err := fleet.CheckGroupName(d.Group); err != nil {
			return d, notes, err
		}
	}
	if d.CallRegion != "" && !regionRE.MatchString(d.CallRegion) {
		notes = append(notes, fmt.Sprintf("Not filtered by region %q: use an AWS region such as us-west-2.", d.CallRegion))
		d.CallRegion = ""
	}
	return d, notes, nil
}

// monthWhy is checkMonth's reason, without the field name.
func monthWhy(err error) string {
	_, why, _ := strings.Cut(err.Error(), ": ")
	return why
}

// breakCardLimit is the maximum number of rows shown in each dashboard breakdown card;
// the rest are behind "View all".
const breakCardLimit = 10

// breakRow is a row of a breakdown: its spend against the compare month, and a bar.
type breakRow struct {
	Key        string   `json:"key"`
	USD        float64  `json:"tracked_usd"`
	Users      int      `json:"active_users"`
	CompareUSD *float64 `json:"compare_usd,omitempty"`
	Change     *float64 `json:"change_percent,omitempty"`
	// New is true with a compare month in which the row had no spend.
	New bool `json:"new,omitempty"`
	// Bar is the bar's width, in percent of the largest row; Share the row's share of the total.
	Bar   float64 `json:"-"`
	Share float64 `json:"share_percent"`
	// Href links the row label (e.g. to a setup page); Title overrides the hover tooltip when set.
	Href  string `json:"-"`
	Title string `json:"-"`
}

func capBreakRows(rows []breakRow, n int) ([]breakRow, int) {
	if len(rows) <= n {
		return rows, len(rows)
	}
	return rows[:n], len(rows)
}

// setupBreakRows turns sorted dashboard setupRows into breakdown bar rows for the "By setup" card.
// Display IDs are disambiguated with their account ID only when two visible setups share a display ID.
func setupBreakRows(setups []setupRow, month string, compare bool) []breakRow {
	dispCount := map[string]int{}
	top, total := 0.0, 0.0
	for _, s := range setups {
		dispCount[s.Report.Display()]++
		top = max(top, s.Stats.TrackedUSD)
		total += s.Stats.TrackedUSD
	}
	out := make([]breakRow, 0, len(setups))
	for _, s := range setups {
		disp := s.Report.Display()
		label := disp
		if dispCount[disp] > 1 {
			label = disp + " (" + s.Report.Account + ")"
		}
		title := disp + " · " + s.Report.Account
		r := breakRow{
			Key:   label,
			USD:   s.Stats.TrackedUSD,
			Users: s.Report.Users.Onboarded,
			Href:  s.Href + "?month=" + url.QueryEscape(month),
			Title: title,
		}
		if top > 0 {
			r.Bar = s.Stats.TrackedUSD / top * 100
		}
		if total > 0 {
			r.Share = float64(int(s.Stats.TrackedUSD/total*1000+0.5)) / 10
		}
		if compare {
			was := 0.0
			if s.Stats.CompareUSD != nil {
				was = *s.Stats.CompareUSD
			}
			r.CompareUSD = &was
			r.Change = usage.Change(s.Stats.TrackedUSD, was)
			r.New = was == 0 && s.Stats.TrackedUSD > 0
		}
		out = append(out, r)
	}
	return out
}

// breakRows makes rows of cur against prev (nil for no comparison), largest first.
func breakRows(cur, prev []fleet.SliceUsage, compare bool) []breakRow {
	was := map[string]float64{}
	for _, p := range prev {
		was[p.Key] = p.TrackedUSD
	}
	out := []breakRow{}
	top, total := 0.0, 0.0
	for _, c := range cur {
		top, total = max(top, c.TrackedUSD), total+c.TrackedUSD
	}
	for _, c := range cur {
		r := breakRow{Key: c.Key, USD: c.TrackedUSD, Users: c.ActiveUsers}
		if top > 0 {
			r.Bar = c.TrackedUSD / top * 100
		}
		if total > 0 {
			r.Share = float64(int(c.TrackedUSD/total*1000+0.5)) / 10
		}
		if compare {
			w := was[c.Key]
			r.CompareUSD, r.Change = &w, usage.Change(c.TrackedUSD, w)
			r.New = w == 0 && c.TrackedUSD > 0
		}
		out = append(out, r)
	}
	return out
}

// monthLink is the request's URL without its month, ready for "month=…" to be appended: the
// trend chart's links to a month.
func monthLink(u *url.URL) string {
	q := u.Query()
	q.Del("month")
	if len(q) == 0 {
		return u.Path + "?"
	}
	return u.Path + "?" + q.Encode() + "&"
}

// series is a line or bar series of a chart: one value per day (nil where there is none yet).
type series struct {
	Name   string     `json:"name"`
	Month  string     `json:"month"`
	Daily  []*float64 `json:"daily"`
	Cumul  []*float64 `json:"cumulative"`
	Partly []bool     `json:"partial"`
}

// forecastLine is the forecast's segment: from the last day with spend to the month's end.
type forecastLine struct {
	FromDay int     `json:"from_day"`
	From    float64 `json:"from"`
	ToDay   int     `json:"to_day"`
	To      float64 `json:"to"`
	// Daily is the average of the complete days, for the daily chart's remaining days.
	Daily float64 `json:"daily"`
}

// monthSeries is month's spend by day, pick kept; days is the chart's length.
func monthSeries(us map[string]*usage.FleetUsage, month string, pick fleet.Pick, now time.Time) series {
	return daySeries(month, fleet.UsageByDay(us, month, pick, now))
}

// daySeries is month's spend by day, daily and cumulative, as the charts draw it.
func daySeries(month string, days []fleet.DayUsage) series {
	s := series{Name: shortMonth(month), Month: month}
	run := 0.0
	for _, d := range days {
		v := d.TrackedUSD
		run += v
		c := float64(int64(run*100+0.5)) / 100
		s.Daily, s.Cumul, s.Partly = append(s.Daily, &v), append(s.Cumul, &c), append(s.Partly, d.Partial)
	}
	return s
}

// forecastOf is the forecast segment of month's series s; nil without a forecast or for a past
// month.
func forecastOf(s series, month string, forecast *float64, now time.Time) *forecastLine {
	if forecast == nil || month != now.UTC().Format("2006-01") || len(s.Cumul) == 0 || s.Cumul[len(s.Cumul)-1] == nil {
		return nil
	}
	n := fleet.DaysIn(month)
	from := *s.Cumul[len(s.Cumul)-1]
	f := &forecastLine{FromDay: len(s.Cumul), From: from, ToDay: n, To: *forecast}
	if left := n - len(s.Cumul); left > 0 {
		f.Daily = float64(int64((*forecast-from)/float64(left)*100+0.5)) / 100
	}
	return f
}

// forecastOn is the forecast for a day after the last with spend, cumulative or that day's
// alone, as the charts draw it; nil for the other days.
func forecastOn(f *forecastLine, day int, cumulative bool) *float64 {
	if f == nil || day <= f.FromDay || day > f.ToDay {
		return nil
	}
	if !cumulative {
		v := f.Daily
		return &v
	}
	v := f.From + (f.To-f.From)*float64(day-f.FromDay)/float64(max(1, f.ToDay-f.FromDay))
	v = float64(int64(v*100+0.5)) / 100
	return &v
}

// chartData is what the dashboard's charts draw. The same numbers are in the tables of the page.
type chartData struct {
	Series   []series      `json:"series"`
	Forecast *forecastLine `json:"forecast,omitempty"`
	// Trend is the spend of the last 12 months; TrendForecast the current month's forecast.
	Trend         []fleet.MonthUsage `json:"trend"`
	TrendForecast *float64           `json:"trend_forecast,omitempty"`
	// Limit is the person's monthly limit on My usage, a reference line on the cumulative chart.
	Limit *float64 `json:"limit,omitempty"`
	// Month is the month the page shows, the trend's highlighted bar; MonthHref is the page's URL
	// for a link to another month (monthLink), the trend's bars and rows.
	Month     string `json:"month,omitempty"`
	MonthHref string `json:"-"`
	// Monthly ranks the models in the last 6 months; Daily in the days of the month.
	Monthly fleet.Ranking `json:"monthly"`
	Daily   fleet.Ranking `json:"daily"`
}

// seriesHasSpend reports whether any day in any series has positive spend.
func seriesHasSpend(ss []series) bool {
	for _, s := range ss {
		for _, v := range s.Daily {
			if v != nil && *v > 0 {
				return true
			}
		}
	}
	return false
}

// HasSpend reports whether any day in any series has positive spend.
func (c chartData) HasSpend() bool { return seriesHasSpend(c.Series) }

// HasTrend reports whether any month in Trend has positive spend.
func (c chartData) HasTrend() bool {
	for _, m := range c.Trend {
		if m.TrackedUSD > 0 {
			return true
		}
	}
	return false
}

// HasRank reports whether either monthly or daily model ranking has any models.
func (c chartData) HasRank() bool {
	return len(c.Monthly.Models) > 0 || len(c.Daily.Models) > 0
}

// setupRow is a row of the setups table.
type setupRow struct {
	Report fleet.Report `json:"report"`
	// AccountName is the account's configured name.
	AccountName string           `json:"account_name,omitempty"`
	Groups      []string         `json:"groups,omitempty"`
	Stats       fleet.SetupStats `json:"stats"`
	// Active is the active of onboarded users this month, "" without usage.
	Active string `json:"-"`
	Status status `json:"status"`
	Href   string `json:"-"`
}

// stoppedCauses is each stopped setup's cause, keyed like Usage.
func stoppedCauses(st []fleet.Stopped) map[string]string {
	out := map[string]string{}
	for _, x := range st {
		out[fleet.Key(x.Account, x.ID)] = x.Cause
	}
	return out
}

// status is a setup's or user's status, as a badge.
type status struct {
	Text  string `json:"text"`
	Class string `json:"class"`
}

// setupStatus is r's badge; stopped is the cause when its daily usage stopped (fleet.Stopped).
func setupStatus(r fleet.Report, now time.Time, stopped string) status {
	switch {
	case r.Status == fleet.StatusMoved && r.MovedTo != "":
		return status{"moved to " + r.MovedTo, "muted"}
	case r.Status != fleet.StatusActive:
		return status{r.Status, "muted"}
	case fleet.Stale(r, now):
		return status{fmt.Sprintf("stale %dh", int(now.Sub(r.ReportedAt).Hours())), "bad"}
	case stopped == fleet.StoppedRun:
		return status{"daily run stopped", "bad"}
	case stopped == fleet.StoppedExport:
		return status{"export stopped", "bad"}
	case r.Users.Paused > 0:
		return status{fmt.Sprintf("%d paused", r.Users.Paused), "warn"}
	case r.Users.NearLimit > 0:
		return status{fmt.Sprintf("%d near limit", r.Users.NearLimit), "warn"}
	}
	return status{"healthy", "good"}
}

// topModel is a row of the top models: the month's rank and the move against the month before.
type topModel struct {
	Rank   int     `json:"rank"`
	Model  string  `json:"model"`
	USD    float64 `json:"tracked_usd"`
	Share  float64 `json:"share_percent"`
	Users  int     `json:"active_users"`
	Change *int    `json:"change,omitempty"`
}

// dashboard is the dashboard page and /api/dashboard.
type dashboard struct {
	// uncompared is the compare months dropped because no setup in view sent usage for them.
	uncompared []string
	Query      dashQuery     `json:"query"`
	Summary    fleet.Summary `json:"summary"`
	// AsOf is when the oldest usage file's cost export was read.
	AsOf          string     `json:"as_of,omitempty"`
	Charts        chartData  `json:"charts"`
	Regions       []breakRow `json:"regions"`
	RegionsTotal  int        `json:"-"`
	Products      []breakRow `json:"products"`
	ProductsTotal int        `json:"-"`
	Groups        []breakRow `json:"groups"`
	GroupsTotal   int        `json:"-"`
	BySetup       []breakRow `json:"by_setup"`
	BySetupTotal  int        `json:"-"`
	TopModels     []topModel `json:"top_models"`
	Setups        []setupRow `json:"setups"`
	Notices       []notice   `json:"notices,omitempty"`
	// ModelsUnsplit and RegionsUnsplit: no setup in the months shown splits its spend by model or
	// by region called from, so the cards say why instead of ranking one "unknown".
	ModelsUnsplit  bool `json:"models_unsplit,omitempty"`
	RegionsUnsplit bool `json:"regions_unsplit,omitempty"`
	// SpendHelp explains the setups table's Spend column, with the filters that apply.
	SpendHelp string `json:"-"`
	// Links are the pages behind the cards, by card; a card without one is not a link.
	Links cardLinks `json:"-"`
	// NearBy splits the users near their limit by group (by setup when no setup is in a group),
	// most first: the first nearByShown, then how many more.
	NearBy     []nearCount `json:"near_limit_by,omitempty"`
	NearByMore int         `json:"near_limit_by_more,omitempty"`

	// Options of the filters.
	ProductOptions []string   `json:"-"`
	RegionOptions  []string   `json:"-"`
	GroupOptions   []string   `json:"-"`
	GroupInfo      *groupInfo `json:"-"`
}

// cardLinks are the pages and filters behind the dashboard's cards.
type cardLinks struct {
	Spend, Forecast, Active, Reporting, Stale, Near string
	// SpendLabel names where the spend card goes, for screen readers.
	SpendLabel string
	// Days and Months are Spend over time behind the spend and trend charts.
	Days, Months string
}

// linksOf links each card to the page that lists what it counts, keeping the filters that page
// has. The users and setups pages show the setups' current state, so only the current month's
// cards link there; a past month's spend links to its days.
func linksOf(q dashQuery, cur string) cardLinks {
	with := func(path string, kv ...string) string {
		v := url.Values{}
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] != "" {
				v.Set(kv[i], kv[i+1])
			}
		}
		if len(v) == 0 {
			return path
		}
		return path + "?" + v.Encode()
	}
	acc, ids := strings.Join(q.Accounts, ","), strings.Join(q.IDs, ",")
	days := with("/spend", "by", "day", "month", q.Month, "group", q.Group, "account", acc, "id", ids, "product", q.Product, "call_region", q.CallRegion)
	months := with("/spend", "by", "month", "month", q.Month, "months", "12", "group", q.Group, "account", acc, "id", ids, "product", q.Product, "call_region", q.CallRegion)
	if q.Month != cur {
		return cardLinks{Spend: days, SpendLabel: "View the month's spend by day", Days: days, Months: months}
	}
	return cardLinks{
		Days:       days,
		Months:     months,
		Spend:      with("/setups", "group", q.Group, "account", acc, "id", ids, "sort", "spend"),
		SpendLabel: "View setups by spend",
		Forecast:   with("/setups", "group", q.Group, "account", acc, "id", ids, "sort", "forecast"),
		Active:     with("/users", "status", "active", "group", q.Group, "account", acc, "id", ids, "product", q.Product),
		Reporting:  with("/setups", "group", q.Group, "account", acc, "id", ids, "sort", "reported", "dir", "asc"),
		Stale:      with("/setups", "group", q.Group, "account", acc, "id", ids, "reporting", "stale"),
		Near:       with("/users", "status", "paused,near", "group", q.Group, "account", acc, "id", ids, "product", q.Product, "sort", "limit-used", "dir", "desc"),
	}
}

// nearByShown is how many groups (or setups) the near-limit card names.
const nearByShown = 3

// nearCount is how many users near their limit a group or setup has.
type nearCount struct {
	Name string `json:"name"`
	N    int    `json:"near_limit"`
}

// nearBreakdown counts the installed setups' users near their limit (of product, if set) by
// group, or by setup when none of the setups is in a group; setups in no group count as "no
// group". A setup in two groups counts in each. Most first, then by name.
func nearBreakdown(reports []fleet.Report, groups []fleet.Group, product string) ([]nearCount, int) {
	count := map[string]int{}
	grouped := slices.ContainsFunc(reports, func(r fleet.Report) bool { return len(groupsOf(groups, r.Account, r.ID)) > 0 })
	for _, r := range reports {
		if r.Status != fleet.StatusActive {
			continue
		}
		n := r.Users.NearLimit
		if product != "" {
			n = 0
			for _, p := range fleet.ReportProducts(r) {
				if p.Product == product {
					n = p.Users.NearLimit
				}
			}
		}
		if n == 0 {
			continue
		}
		names := []string{r.ID}
		if grouped {
			names = groupsOf(groups, r.Account, r.ID)
			if len(names) == 0 {
				names = []string{"no group"}
			}
		}
		for _, g := range names {
			count[g] += n
		}
	}
	out := []nearCount{}
	for name, n := range count {
		out = append(out, nearCount{name, n})
	}
	slices.SortFunc(out, func(a, b nearCount) int { return cmp.Or(cmp.Compare(b.N, a.N), strings.Compare(a.Name, b.Name)) })
	if len(out) > nearByShown {
		return out[:nearByShown], len(out) - nearByShown
	}
	return out, 0
}

// groupsOf names the groups of groups that have the setup.
func groupsOf(groups []fleet.Group, account, id string) []string {
	var out []string
	for _, g := range groups {
		if g.Contains(account, id) {
			out = append(out, g.Name)
		}
	}
	return out
}

// buildDashboard makes the dashboard of what the admin may see. Every number comes from
// internal/fleet, as fleet report computes it.
func buildDashboard(v *data.View, q dashQuery, now time.Time) (dashboard, error) {
	reports, groups, err := scope(v, query{Group: q.Group, Accounts: q.Accounts, IDs: q.IDs})
	var unpicked *notice
	if err != nil && (len(q.Accounts) > 0 || len(q.IDs) > 0) {
		n := info(fmt.Sprintf("No setup matches %s, so every setup is shown.", strings.Join(append(slices.Clone(q.Accounts), q.IDs...), " / ")))
		unpicked, q.Accounts, q.IDs = &n, nil, nil
		reports, groups, err = scope(v, query{Group: q.Group})
	}
	if err != nil {
		return dashboard{}, err
	}
	cm := now.UTC().Format("2006-01")
	avail := dataMonths(v, cm)
	var settled *notice
	if q.MonthAuto {
		href := func(m string) string { return "?month=" + m }
		if q.url != nil {
			href = func(m string) string { return withParam(q.url, "month", m) }
		}
		if m, n := settleMonth(v.Usage, reports, cm, href); n != nil {
			q.Month, settled = m, n
			if q.CompareAuto {
				q.Compare = []string{prevMonth(m)}
			}
		}
	} else if m, note := fallbackMonth(q.Month, avail, cm, hasMonthData(v, cm)); note != "" {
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
	// A month no setup here sent usage for isn't a $0 month: there's nothing to compare with.
	var dropped *notice
	var uncompared []string
	q.Compare = slices.DeleteFunc(slices.Clone(q.Compare), func(m string) bool {
		if len(usageOf(v.Usage[m], reports)) > 0 {
			return false
		}
		uncompared = append(uncompared, m)
		if !q.CompareAuto {
			n := info(fmt.Sprintf("Not compared with %s: no setup here sent usage for it (not installed yet, or reporting was off).", longMonth(m)))
			dropped = &n
		}
		return true
	})
	compare := q.CompareTo()
	cur, prev := usageOf(v.Usage[q.Month], reports), usageOf(v.Usage[compare], reports)
	d := dashboard{Query: q, Regions: []breakRow{}, Products: []breakRow{}, Groups: []breakRow{}, BySetup: []breakRow{}, TopModels: []topModel{}, Setups: []setupRow{}}
	months := fleet.LastMonths(q.Month, 12)
	byMonth := map[string]map[string]*usage.FleetUsage{}
	products, regions := map[string]bool{}, map[string]bool{}
	for _, m := range append(slices.Clone(months), q.Compare...) {
		byMonth[m] = usageOf(v.Usage[m], reports)
		for _, p := range fleet.UsageProducts(byMonth[m]) {
			products[p] = true
		}
		for _, r := range fleet.UsageByRegion(byMonth[m], "") {
			if r.Key != usage.UnknownRegion {
				regions[r.Key] = true
			}
		}
	}
	if unpicked != nil {
		d.Notices = append(d.Notices, *unpicked)
	}
	if settled != nil {
		d.Notices = append(d.Notices, *settled)
	}
	if dropped != nil {
		d.Notices = append(d.Notices, *dropped)
	}
	d.uncompared = uncompared
	d.ProductOptions, d.RegionOptions = slices.Sorted(maps.Keys(products)), slices.Sorted(maps.Keys(regions))
	for _, g := range v.Groups {
		d.GroupOptions = append(d.GroupOptions, g.Name)
	}
	if q.Product != "" && len(products) > 0 && !products[q.Product] {
		d.Notices = append(d.Notices, notice{Kind: "info", Text: fmt.Sprintf("No usage of product %s in these months, so every product is shown.", q.Product)})
		q.Product, d.Query.Product = "", ""
	}
	if q.CallRegion != "" && len(regions) > 0 && !regions[q.CallRegion] {
		d.Notices = append(d.Notices, notice{Kind: "info", Text: fmt.Sprintf("No usage called from %s in these months, so every region is shown.", q.CallRegion)})
		q.CallRegion, d.Query.CallRegion = "", ""
	}
	pick := q.pick()
	d.Summary = fleet.SummarizeFleet(reports, cur, prev, q.Month, compare, pick, now)
	d.Links = linksOf(q, cm)
	d.NearBy, d.NearByMore = nearBreakdown(reports, groups, q.Product)
	if t, err := time.Parse(time.RFC3339, fleet.UsageAsOf(cur)); err == nil {
		d.AsOf = t.UTC().Format("2 Jan 15:04 UTC")
	}

	// Charts.
	main := monthSeries(cur, q.Month, pick, now)
	d.Charts.Series = append(d.Charts.Series, main)
	for _, m := range q.Compare {
		d.Charts.Series = append(d.Charts.Series, monthSeries(byMonth[m], m, pick, now))
	}
	d.Charts.Forecast = forecastOf(main, q.Month, d.Summary.ForecastUSD, now)
	d.Charts.Trend = fleet.UsageByMonth(byMonth, months, pick, now)
	d.Charts.Month = q.Month
	if q.url != nil {
		d.Charts.MonthHref = monthLink(q.url)
	}
	if q.Month == cm {
		d.Charts.TrendForecast = d.Summary.ForecastUSD
	}
	d.Charts.Monthly = fleet.RankModels(byMonth, months[len(months)-6:], q.Product)
	d.Charts.Daily = fleet.RankModelsByDay(cur, q.Month, q.Product, now)
	if onlyUnknown := func(ms []fleet.ModelRank) bool {
		return len(ms) > 0 && !slices.ContainsFunc(ms, func(m fleet.ModelRank) bool { return m.Model != fleet.UnknownModel })
	}; onlyUnknown(d.Charts.Monthly.Models) {
		d.ModelsUnsplit = true
		d.Charts.Monthly.Models, d.Charts.Daily.Models = nil, nil
	}
	for i, m := range d.Charts.Monthly.Models {
		last := m.Periods[len(m.Periods)-1]
		if i == 5 || last.Rank == 0 {
			break
		}
		d.TopModels = append(d.TopModels, topModel{Rank: last.Rank, Model: m.Model, USD: last.TrackedUSD, Share: last.SharePercent,
			Users: last.ActiveUsers, Change: m.Change})
	}

	// Breakdowns, against the compare month through the same day.
	through := fleet.Through(prev, fleet.CompareDay(q.Month, now))
	keep := func(rs []fleet.SliceUsage) []fleet.SliceUsage {
		return slices.DeleteFunc(rs, func(r fleet.SliceUsage) bool { return q.CallRegion != "" && r.Key != q.CallRegion })
	}
	d.Regions, d.RegionsTotal = capBreakRows(breakRows(keep(fleet.UsageByRegion(cur, q.Product)), keep(fleet.UsageByRegion(through, q.Product)), compare != ""), breakCardLimit)
	if len(d.Regions) == 1 && d.Regions[0].Key == usage.UnknownRegion {
		d.Regions, d.RegionsTotal, d.RegionsUnsplit = []breakRow{}, 0, true
	}
	asSlices := func(ps []fleet.ProductUsage) []fleet.SliceUsage {
		out := make([]fleet.SliceUsage, len(ps))
		for i, p := range ps {
			out[i] = fleet.SliceUsage{Key: p.Product, Setups: p.Setups, ActiveUsers: p.ActiveUsers, TrackedUSD: p.TrackedUSD}
		}
		return out
	}
	d.Products, d.ProductsTotal = capBreakRows(breakRows(asSlices(fleet.UsageByProduct(cur, pick)), asSlices(fleet.UsageByProduct(through, pick)), compare != ""), breakCardLimit)

	// Setups, and the groups from them.
	ingroup := map[string]bool{}
	byGroup := map[string]*[2]float64{}
	var noGroup [2]float64
	stopped := stoppedCauses(fleet.StoppedUsage(reports, cur, v.Own(), q.Month, now))
	for _, r := range reports {
		k := fleet.Key(r.Account, r.ID)
		row := setupRow{Report: r, Groups: groupsOf(groups, r.Account, r.ID), Status: setupStatus(r, now, stopped[k]),
			Stats: fleet.StatsOf(r, cur[k], prev[k], q.Month, compare, pick, now),
			Href:  "/setups/" + url.PathEscape(r.Account) + "/" + url.PathEscape(r.ID)}
		if n, of, ok := fleet.Active(cur[k], q.Month); ok {
			row.Active = fmt.Sprintf("%d/%d", n, of)
		}
		was := 0.0
		if row.Stats.CompareUSD != nil {
			was = *row.Stats.CompareUSD
		}
		for _, g := range row.Groups {
			s := byGroup[g]
			if s == nil {
				s = &[2]float64{}
				byGroup[g] = s
			}
			s[0], s[1] = s[0]+row.Stats.TrackedUSD, s[1]+was
			ingroup[k] = true
		}
		if !ingroup[k] {
			noGroup[0], noGroup[1] = noGroup[0]+row.Stats.TrackedUSD, noGroup[1]+was
		}
		// Removed setups of earlier months still count in the sums; the table lists those with spend
		// in the months shown, so its rows add up to the cards.
		if r.Status == fleet.StatusActive || r.Month >= cm || row.Stats.TrackedUSD > 0 || was > 0 {
			d.Setups = append(d.Setups, row)
		}
	}
	slices.SortStableFunc(d.Setups, func(a, b setupRow) int {
		return cmp.Or(cmp.Compare(b.Stats.TrackedUSD, a.Stats.TrackedUSD), cmp.Compare(b.Report.SpendUSD, a.Report.SpendUSD),
			cmp.Compare(a.Report.Account, b.Report.Account), cmp.Compare(a.Report.ID, b.Report.ID))
	})
	var gcur, gprev []fleet.SliceUsage
	for _, g := range groups {
		s := byGroup[g.Name]
		if s == nil {
			s = &[2]float64{}
		}
		gcur, gprev = append(gcur, fleet.SliceUsage{Key: g.Name, TrackedUSD: cents(s[0])}), append(gprev, fleet.SliceUsage{Key: g.Name, TrackedUSD: cents(s[1])})
	}
	// "(no group)" sets the groups against the rest; with no group at all, the card says how to make one.
	if v.Access.Global && q.Group == "" && len(groups) > 0 && (noGroup[0] > 0 || noGroup[1] > 0) {
		gcur, gprev = append(gcur, fleet.SliceUsage{Key: "(no group)", TrackedUSD: cents(noGroup[0])}), append(gprev, fleet.SliceUsage{Key: "(no group)", TrackedUSD: cents(noGroup[1])})
	}
	slices.SortStableFunc(gcur, func(a, b fleet.SliceUsage) int { return cmp.Compare(b.TrackedUSD, a.TrackedUSD) })
	d.Groups, d.GroupsTotal = capBreakRows(breakRows(gcur, gprev, compare != ""), breakCardLimit)
	d.BySetup, d.BySetupTotal = capBreakRows(setupBreakRows(d.Setups, q.Month, compare != ""), breakCardLimit)

	if q.CallRegion != "" {
		d.Notices = append(d.Notices, info("The models aren't split by region in the usage files: the model ranking shows every region."))
	}
	if !billed(cur, reports) {
		d.Notices = append(d.Notices, hint(fmt.Sprintf("No billed usage for %s yet · AWS bills each day about a day later, and setups send it at 07:00 UTC", longMonth(q.Month))))
	} else {
		// When nothing is split, the model cards say so themselves.
		if n := unsplitNote(cur, q.Product, "model"); n != nil && !d.ModelsUnsplit {
			d.Notices = append(d.Notices, *n)
		}
		d.Notices = append(d.Notices, usageNotices(reports, cur, v.Own(), q.Month, now, nil)...)
	}
	var only []string
	if q.CallRegion != "" {
		only = append(only, "called from "+q.CallRegion)
	}
	if q.Product != "" {
		only = append(only, "product "+q.Product)
	}
	d.SpendHelp = "Tracked spend of personal roles from each setup's daily usage file (the cost export)"
	if len(only) > 0 {
		d.SpendHelp += ", " + strings.Join(only, ", ")
	}
	d.SpendHelp += "; the comparison runs through the same day of the month for the current month."
	return d, nil
}

func cents(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }

func shortMonth(m string) string {
	t, err := time.Parse("2006-01", m)
	if err != nil {
		return m
	}
	return t.Format("Jan 2006")
}

func longMonth(m string) string {
	t, err := time.Parse("2006-01", m)
	if err != nil {
		return m
	}
	return t.Format("January 2006")
}
