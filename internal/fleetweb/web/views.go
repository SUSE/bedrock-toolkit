package web

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// Views are the report's views, as fleet report --by.
var Views = []string{"setup", "group", "user", "region", "model", "product", "day", "month"}

var viewTitles = map[string]string{"setup": "Setups", "user": "Users", "product": "Products", "day": "Spend", "month": "Spend", "group": "Groups",
	"region": "Regions", "model": "Models"}

var viewSubtitles = map[string]string{
	"setup":   "Bedrock setups reporting in your scope.",
	"group":   "Spend and activity by group — each group is a set of setups scoped to a group admin.",
	"user":    "Users across setups in your scope.",
	"region":  "Spend by the region users call Bedrock from, as AWS bills it.",
	"model":   "Bedrock spend and token usage by model.",
	"product": "Spend and active users by product.",
	"day":     "Daily and monthly Bedrock spend across your scope.",
	"month":   "Daily and monthly Bedrock spend across your scope.",
}

// query is a report request's filters.
type query struct {
	By       string
	Accounts []string
	IDs      []string
	Group    string
	Product  string
	// CallRegion keeps the usage called from one region (the products and spend views).
	CallRegion string
	Month      string
	Months     int
	// MonthAuto is true when Month is the default rather than chosen.
	MonthAuto bool
	// monthNote says why the month asked for isn't shown.
	monthNote string
	Sort      string
	// Dir is asc or desc; empty is the column's default.
	Dir string
	// Status keeps the users view's users with any of these statuses (userStatuses); with one, the
	// view lists the users of every account in scope rather than one account's.
	Status []string
	// Reporting is "stale" to keep only the setups that stopped reporting, or "stopped" for those
	// that still report but whose daily usage stopped (fleet.StoppedUsage).
	Reporting string
	// names are the configured account names (not a filter).
	names map[string]string
	// own is each setup's usage file of its report's month (data.View.Own).
	own map[string]*usage.FleetUsage
	// url is the request's, for links to other months (nil in tests that don't need them).
	url *url.URL
	// csrf is the session's CSRF token, for inline POST actions (such as "View as admin").
	csrf string
	// viewerAccount is the signed-in caller's AWS account ID, used to determine which group
	// readers are in scope for non-global admins.
	viewerAccount string
}

// accountLabel is an account ID, or "name (ID)" when it has a configured name; s may be
// <account>/<id>.
func accountLabel(names map[string]string, s string) string {
	id, _, _ := strings.Cut(s, "/")
	if n := names[id]; n != "" {
		return n + " (" + s + ")"
	}
	return s
}

var monthRE = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

func list(q url.Values, name string) []string {
	var out []string
	for _, v := range q[name] {
		for _, s := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' }) {
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	return out
}

// parseQuery reads and checks the filters, as fleet report checks its flags.
func parseQuery(q url.Values, now time.Time) (query, error) {
	rawIDs := list(q, "id")
	ids := make([]string, len(rawIDs))
	for i, id := range rawIDs {
		ids[i] = config.CanonicalID(id)
	}
	r := query{By: cmp.Or(q.Get("by"), "setup"), Accounts: list(q, "account"), IDs: ids, Group: q.Get("group"),
		Product: strings.TrimSpace(q.Get("product")), Month: q.Get("month"), Sort: q.Get("sort"), Dir: q.Get("dir"), Months: 6,
		CallRegion: strings.TrimSpace(q.Get("call_region"))}
	if r.CallRegion != "" && !regionRE.MatchString(r.CallRegion) {
		return r, errors.New("call_region: use an AWS region such as us-west-2")
	}
	if !slices.Contains(Views, r.By) {
		return r, fmt.Errorf("unknown view %q", r.By)
	}
	if r.By == "setup" || r.By == "user" {
		r.Sort = cmp.Or(r.Sort, "spend")
	}
	if err := checkSort(q); err != nil {
		return r, err
	}
	cur := now.UTC().Format("2006-01")
	if r.Month == "" {
		r.Month, r.MonthAuto = cur, true
	}
	if err := checkMonth("month", r.Month, cur); err != nil {
		// As the dashboard: show the current month and say why, rather than refuse the page. A
		// month carried from another page (month.go) is never invalid; a typed one may be.
		if slices.Contains(monthViews, r.By) {
			r.monthNote = fmt.Sprintf("Can't show month %q (%s), so this is the latest month.", r.Month, monthWhy(err))
		}
		r.Month, r.MonthAuto = cur, true
	}
	if s := q.Get("months"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > data.Months {
			return r, fmt.Errorf("months: 1 to %d", data.Months)
		}
		r.Months = n
	}
	if r.Group != "" {
		if err := fleet.CheckGroupName(r.Group); err != nil {
			return r, err
		}
	}
	r.Status, r.Reporting = list(q, "status"), q.Get("reporting")
	for _, s := range r.Status {
		if !slices.Contains(userStatuses, s) {
			return r, fmt.Errorf("status: one or more of %s", strings.Join(userStatuses, ", "))
		}
	}
	if r.Reporting != "" && r.Reporting != "stale" && r.Reporting != "stopped" {
		return r, errors.New("reporting: stale, stopped, or nothing for every setup")
	}
	return r, nil
}

// userStatuses are the users view's status filters: spent this month, paused, near their limit
// (fleet.NearLimitPercent of their own limit) and not set up.
var userStatuses = []string{"active", "paused", "near", "notsetup"}

// statusOptions are the users view's status choices; a combination from the URL that isn't one
// stays, so the select sends it back.
func statusOptions(picked []string) [][2]string {
	out := [][2]string{{"", "All"}, {"active", "Active this month"}, {"paused", "Paused"},
		{"near", fmt.Sprintf("Near limit (≥ %d%%)", fleet.NearLimitPercent)}, {"paused,near", "Paused or near limit"}, {"notsetup", "Not set up"}}
	if p := strings.Join(picked, ","); !slices.ContainsFunc(out, func(o [2]string) bool { return o[0] == p }) {
		out = append(out, [2]string{p, p})
	}
	return out
}

// userIs reports whether p has status s of userStatuses. Active is from the user's budget spend in
// the report, so it can differ by a cent's rounding from the dashboard's count from daily usage.
func userIs(p fleet.Person, s string) bool {
	switch s {
	case "active":
		return p.SpendUSD >= 0.01
	case "paused":
		return p.Paused
	case "near":
		return nearLimit(p)
	case "notsetup":
		return !p.SetUp
	}
	return false
}

func nearLimit(p fleet.Person) bool {
	return p.LimitUSD > 0 && p.SpendUSD >= p.LimitUSD*fleet.NearLimitPercent/100
}

// values is the query as URL values, for links and the CSV export.
func (q query) values() url.Values {
	v := url.Values{}
	set := func(k, val, def string) {
		if val != "" && val != def {
			v.Set(k, val)
		}
	}
	set("by", q.By, "")
	if len(q.Accounts) > 0 {
		v.Set("account", strings.Join(q.Accounts, ","))
	}
	if len(q.IDs) > 0 {
		v.Set("id", strings.Join(q.IDs, ","))
	}
	set("group", q.Group, "")
	set("product", q.Product, "")
	set("call_region", q.CallRegion, "")
	if q.By != "group" {
		set("month", q.Month, "")
	}
	if q.Months != 6 {
		v.Set("months", strconv.Itoa(q.Months))
	}
	set("sort", q.Sort, map[bool]string{true: "spend"}[q.By == "setup" || q.By == "user"])
	set("dir", q.Dir, "")
	if len(q.Status) > 0 {
		v.Set("status", strings.Join(q.Status, ","))
	}
	set("reporting", q.Reporting, "")
	return v
}

// cellLink is one item in a multi-item cell (such as a group's members or admins).
type cellLink struct {
	Text  string
	Href  string
	Title string
	Copy  string
	Muted bool
}

// cellPost is an inline CSRF-protected POST button rendered inside a table cell.
type cellPost struct {
	Action string
	Field  string
	Value  string
	CSRF   string
	Label  string
	Title  string
}

// cell is one table cell; Bar draws a meter after the text.
type cell struct {
	Text    string
	Bar     float64
	BarMax  float64
	Numeric bool
	// Class colours the text (good, bad); Badge shows it as a badge of that class.
	Class string
	Badge string
	// Href links the text; Sub is a second, muted line.
	Href string
	Sub  string
	// Links renders a compact list of items (linked or plain with tooltips) in the cell.
	Links []cellLink
	// Post renders an inline CSRF-protected POST button (omitted from CSV).
	Post *cellPost
	// SortNum is the value the cell sorts by when its text doesn't say it (a time).
	SortNum *float64
	// Key is an identifier (setup, account, email, region, model): kept on one line, cut with an
	// ellipsis when long, with the full text as its tooltip.
	Key bool
}

// groupMember is one configured member of a fleet group, ready for display.
type groupMember struct {
	Label    string
	Href     string
	Title    string
	WholeAcc bool
}

// groupInfo describes a fleet group's members and admins for the Groups table and group overview.
type groupInfo struct {
	Name    string
	Members []groupMember
	Admins  []principalDisplay
}

// buildGroupInfo turns a fleet.Group into display-ready member links and admin labels.
// Global admins see account IDs and click-to-copy ARNs for all readers. Non-global admins
// see account IDs and click-to-copy ARNs only for readers whose account is in scope (either
// a member account of the group or the viewer's own account); out-of-scope readers omit the
// account ID and ARN so other accounts are never leaked.
func buildGroupInfo(g fleet.Group, reports []fleet.Report, names map[string]string, global bool, viewerAccount string) *groupInfo {
	disp := map[string]string{}
	for _, r := range reports {
		disp[r.Account+"/"+r.ID] = r.Display()
	}
	info := &groupInfo{Name: g.Name}
	var inScope map[string]bool
	if !global {
		inScope = make(map[string]bool, len(g.Members)+1)
		if viewerAccount != "" {
			inScope[viewerAccount] = true
		}
	}
	for _, m := range g.Members {
		if acc, id, ok := strings.Cut(m, "/"); ok {
			if inScope != nil && acc != "" {
				inScope[acc] = true
			}
			showID := id
			if d := disp[acc+"/"+id]; d != "" {
				showID = d
			}
			label := acc + "/" + showID
			info.Members = append(info.Members, groupMember{
				Label: label,
				Href:  "/setups/" + url.PathEscape(acc) + "/" + url.PathEscape(id),
				Title: accountLabel(names, label),
			})
		} else {
			if inScope != nil && m != "" {
				inScope[m] = true
			}
			info.Members = append(info.Members, groupMember{
				Label:    m + " (all setups)",
				Href:     "/setups?account=" + url.QueryEscape(m),
				Title:    accountLabel(names, m) + " — all setups in this account",
				WholeAcc: true,
			})
		}
	}
	for _, r := range g.Readers {
		showARN := global
		if !showARN {
			if acct := arnAccount(r); acct != "" && inScope[acct] {
				showARN = true
			}
		}
		info.Admins = append(info.Admins, formatPrincipal(r, showARN))
	}
	return info
}

type table struct {
	Title  string
	Header []string
	Rows   [][]cell
	// Empty is the empty state's text; "Nothing to show." when unset.
	Empty string
	// Foot is a totals row.
	Foot []cell
	// sorted is the 1-based column the rows are sorted by (0: the view's order); desc its direction.
	sorted int
	desc   bool
}

// result is a view: its tables, notices, and the CSV of its main table (plain numbers).
type result struct {
	Title    string
	Subtitle string `json:"subtitle,omitempty"`
	Tables   []table
	// Summary is the main table's one-line total, under its heading.
	Summary string
	// Help explains columns of the main table, by header, in the header's tooltip.
	Help    map[string]string
	Notices []notice
	// Charts is what Spend over time draws above its table.
	Charts    *chartData
	CSVHeader []string
	CSVRows   [][]string
	// Month is the month shown when it isn't the one asked for (settleMonth).
	Month string `json:"-"`
	// DroppedScope is true when incompatible account/id filters were dropped for the chosen group.
	DroppedScope bool `json:"-"`
}

// notice is a message above a page's tables, in the one notice component every page uses.
type notice struct {
	// Kind is "info", "warn" or "error", or "hint": a muted line under the filters rather than a
	// box, for what only explains the month shown.
	Kind    string   `json:"kind"`
	Text    string   `json:"text"`
	Details []string `json:"details,omitempty"`
	// More labels the Details disclosure; "Show them" when empty.
	More string `json:"-"`
	// Href and Link are an optional link after the text.
	Href string `json:"-"`
	Link string `json:"-"`
}

func info(s string) notice { return notice{Kind: "info", Text: s} }
func warn(s string) notice { return notice{Kind: "warn", Text: s} }
func hint(s string) notice { return notice{Kind: "hint", Text: s} }

// Column explanations, shared by the views that have the column.
const (
	helpActive      = "Users who spent at least $0.01 in the month, of those onboarded; - when no setup sent daily usage."
	helpSpend       = "Tracked spend of personal roles, from each setup's daily usage file (the cost export)."
	helpSpendBilled = helpSpend + " * marks a period still being billed: AWS adds spend up to a day late."
)

func txt(s string) cell    { return cell{Text: s} }
func key(s string) cell    { return cell{Text: s, Key: true} }
func num(v any) cell       { return cell{Text: fmt.Sprint(v), Numeric: true} }
func money(v float64) cell { return cell{Text: cur(v), Numeric: true} }
func usd(v float64) string { return fmt.Sprintf("%.2f", v) }

// cur is dollars and cents as the pages show them: $12,345.67 (the CSV keeps usd's plain numbers).
func cur(v float64) string      { return "$" + money2(v) }
func yesNo(b bool) string       { return map[bool]string{true: "yes", false: "no"}[b] }
func bar(v, top float64) cell   { return cell{Bar: v, BarMax: top} }
func partialMark(p bool) string { return map[bool]string{true: "*", false: ""}[p] }

// scope applies the group and account/id filters to what the admin may see.
func scope(v *data.View, q query) ([]fleet.Report, []fleet.Group, error) {
	reports, groups := v.Reports, v.Groups
	if q.Group != "" {
		i := slices.IndexFunc(groups, func(g fleet.Group) bool { return g.Name == q.Group })
		if i < 0 {
			return nil, nil, fmt.Errorf("no group %q among yours", q.Group)
		}
		reports, groups = groups[i].Keep(reports), groups[i:i+1]
	}
	reports, err := fleet.Filter(reports, q.Accounts, q.IDs)
	return reports, groups, err
}

// usageOf keeps the usage files of reports.
func usageOf(us map[string]*usage.FleetUsage, reports []fleet.Report) map[string]*usage.FleetUsage {
	out := map[string]*usage.FleetUsage{}
	for _, r := range reports {
		if u := us[fleet.Key(r.Account, r.ID)]; u != nil {
			out[fleet.Key(r.Account, r.ID)] = u
		}
	}
	return out
}

// reported is how long ago t was, sorting by t.
func reported(now, t time.Time) cell {
	c := txt(ago(now, t))
	if !t.IsZero() {
		v := float64(t.Unix())
		c.SortNum = &v
	}
	return c
}

func ago(now, t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// monthViews are the views with a Month picker.
var monthViews = []string{"product", "region", "model", "day", "month"}

// buildView makes the view q asks for, from what the admin may see.
func buildView(v *data.View, q query, now time.Time) (result, error) {
	reports, groups, err := scope(v, q)
	var unpicked *notice
	var droppedScope bool
	// If a group filter is active and account/id filters are valid in the viewer's overall scope
	// but don't match anything inside that group (for example when carrying filters across pages),
	// drop the incompatible account/id with a clear notice instead of failing the page.
	if err != nil && q.Group != "" && (len(q.Accounts) > 0 || len(q.IDs) > 0) {
		if _, _, inOverall := scope(v, query{Accounts: q.Accounts, IDs: q.IDs}); inOverall == nil {
			n := info(fmt.Sprintf("%s is not in group %s, so all setups in %s are shown.",
				strings.Join(append(slices.Clone(q.Accounts), q.IDs...), " / "), q.Group, q.Group))
			unpicked, droppedScope = &n, true
			q.Accounts, q.IDs = nil, nil
			reports, groups, err = scope(v, q)
		}
	}
	if err != nil {
		return result{}, err
	}
	cur := now.UTC().Format("2006-01")
	var settled *notice
	if slices.Contains(monthViews, q.By) {
		if q.MonthAuto {
			q.Month, settled = settleMonth(v.Usage, reports, cur, q.monthHref)
		} else if m, note := fallbackMonth(q.Month, dataMonths(v, cur), cur, hasMonthData(v, cur)); note != "" {
			n := info(note)
			q.Month, settled = m, &n
		}
	}
	res, err := buildMonthView(v, q, reports, groups, now)
	if unpicked != nil {
		res.Notices = append([]notice{*unpicked}, res.Notices...)
		res.DroppedScope = droppedScope
	}
	if q.monthNote != "" && q.By != "group" {
		res.Notices = append([]notice{info(q.monthNote)}, res.Notices...)
	}
	if settled != nil {
		res.Notices = append([]notice{*settled}, res.Notices...)
		res.Month = q.Month
	}
	return res, err
}

// monthHref links to the request's page for month m.
func (q query) monthHref(m string) string {
	if q.url == nil {
		return "?month=" + m
	}
	return withParam(q.url, "month", m)
}

func buildMonthView(v *data.View, q query, reports []fleet.Report, groups []fleet.Group, now time.Time) (result, error) {
	cur := now.UTC().Format("2006-01")
	switch q.By {
	case "user":
		return byUser(reports, q), nil
	case "product", "region", "model":
		return byUsage(reports, usageOf(v.Usage[q.Month], reports), q, now)
	case "day":
		us := usageOf(v.Usage[q.Month], reports)
		res, err := byUsage(reports, us, q, now)
		if err == nil {
			pick := q.pick()
			s := monthSeries(us, q.Month, pick, now)
			compare := prevMonth(q.Month)
			sum := fleet.SummarizeFleet(reports, us, usageOf(v.Usage[compare], reports), q.Month, compare, pick, now)
			res.Charts = &chartData{Series: []series{s}, Forecast: forecastOf(s, q.Month, sum.ForecastUSD, now)}
		}
		return res, err
	case "month":
		res, err := byMonth(reports, v.Usage, q, now)
		if err == nil {
			pick := q.pick()
			months := fleet.LastMonths(q.Month, q.Months)
			byMonth := map[string]map[string]*usage.FleetUsage{}
			for _, m := range months {
				byMonth[m] = usageOf(v.Usage[m], reports)
			}
			res.Charts = &chartData{Trend: fleet.UsageByMonth(byMonth, months, pick, now)}
			if q.Month == cur {
				compare := prevMonth(cur)
				res.Charts.TrendForecast = fleet.SummarizeFleet(reports, byMonth[cur], usageOf(v.Usage[compare], reports), cur, compare, pick, now).ForecastUSD
			}
		}
		return res, err
	case "group":
		m, _ := settleMonth(v.Usage, reports, cur, func(string) string { return "/groups" })
		return byGroup(groups, reports, usageOf(v.Usage[m], reports), m, cur, q.names, v.Access.Global, q.viewerAccount, q.csrf), nil
	}
	return bySetup(reports, usageOf(v.Usage[cur], reports), usageOf(v.Usage[prevMonth(cur)], reports), q, now, v.Access.Global || len(v.Access.Groups) > 0), nil
}

// pick is the part of the usage the products and spend views keep.
func (q query) pick() fleet.Pick { return fleet.Pick{Product: q.Product, CallRegion: q.CallRegion} }

// build makes the view and sorts its main table as q asks.
func build(v *data.View, q query, now time.Time) (result, error) {
	res, err := buildView(v, q, now)
	if err != nil {
		return res, err
	}
	return res, sortTable(&res, q)
}

func bySetup(reports []fleet.Report, us, prev map[string]*usage.FleetUsage, q query, now time.Time, showAppliedBy bool) result {
	month := now.UTC().Format("2006-01")
	compare := prevMonth(month)
	reports, hidden := fleet.HideRemoved(reports, month)
	// Stopped is judged against every setup in view, before the filter.
	stopped := stoppedCauses(fleet.StoppedUsage(reports, us, q.own, month, now))
	switch q.Reporting {
	case "stale":
		reports = slices.DeleteFunc(slices.Clone(reports), func(r fleet.Report) bool { return !fleet.Stale(r, now) })
	case "stopped":
		reports = slices.DeleteFunc(slices.Clone(reports), func(r fleet.Report) bool {
			return fleet.Stale(r, now) || stopped[fleet.Key(r.Account, r.ID)] == ""
		})
	}
	stats := map[string]fleet.SetupStats{}
	for _, r := range reports {
		k := fleet.Key(r.Account, r.ID)
		stats[k] = fleet.StatsOf(r, us[k], prev[k], month, compare, fleet.Pick{}, now)
	}
	reports = slices.Clone(reports)
	if fleet.SortReports(reports, q.Sort, stats) != nil { // a column key: sortTable sorts
		_ = fleet.SortReports(reports, "spend", stats)
	}
	csvHeader := []string{"ACCOUNT", "ID", "REGION", "VERSION", "PRODUCTS", "ONBOARDED", "SET UP", "PAUSED", "ACTIVE", "SPEND (USD)", "FORECAST (USD)", "VS " + compare, "MONTH", "REPORTED", "STATUS"}
	if showAppliedBy {
		csvHeader = append(csvHeader, "LAST APPLIED BY")
	}
	res := result{Title: viewTitles["setup"], Subtitle: viewSubtitles["setup"], CSVHeader: csvHeader}
	t := table{Header: []string{"Setup", "Status", "Region", "Version", "Products", "Onboarded", "Set up", "Paused", "Active", "Spend (USD)", "Forecast", "vs " + shortMonth(compare), "Reported"}}
	for _, r := range reports {
		k := fleet.Key(r.Account, r.ID)
		st := stats[k]
		active, csvActive := "-", ""
		if n, of, ok := fleet.Active(us[k], month); ok {
			active, csvActive = fmt.Sprintf("%d/%d", n, of), fmt.Sprint(n)
		}
		forecast, csvForecast := "-", ""
		if st.ForecastUSD != nil {
			forecast, csvForecast = cur(*st.ForecastUSD), usd(*st.ForecastUSD)
		}
		vs, csvVs := cell{Text: "-", Numeric: true}, ""
		if c := change(st.ChangePercent, true); c != nil {
			vs, csvVs = cell{Text: c["Text"], Numeric: true, Class: c["Class"]}, fmt.Sprintf("%.1f", *st.ChangePercent)
		}
		stat := setupStatus(r, now, stopped[k])
		products := strings.Join(fleet.ProductNames(r), ", ")
		t.Rows = append(t.Rows, []cell{{Key: true, Text: r.Display(), Sub: accountLabel(q.names, r.Account), Href: "/setups/" + url.PathEscape(r.Account) + "/" + url.PathEscape(r.ID)},
			{Text: stat.Text, Badge: stat.Class}, key(r.Region), key(r.Version), txt(products), num(r.Users.Onboarded),
			num(r.Users.SetUp), num(r.Users.Paused), {Text: active, Numeric: true}, money(r.SpendUSD), {Text: forecast, Numeric: true}, vs,
			reported(now, r.ReportedAt)})
		row := []string{r.Account, r.Display(), r.Region, r.Version, products, fmt.Sprint(r.Users.Onboarded),
			fmt.Sprint(r.Users.SetUp), fmt.Sprint(r.Users.Paused), csvActive, usd(r.SpendUSD), csvForecast, csvVs, r.Month,
			r.ReportedAt.UTC().Format("2006-01-02 15:04"), r.Status}
		if showAppliedBy {
			var ids []string
			for _, ap := range r.AppliedBy {
				ids = append(ids, ap.Identity)
			}
			row = append(row, strings.Join(ids, ", "))
		}
		if len(q.names) > 0 {
			row = append([]string{q.names[r.Account]}, row...)
		}
		res.CSVRows = append(res.CSVRows, row)
	}
	if len(q.names) > 0 {
		res.CSVHeader = append([]string{"NAME"}, res.CSVHeader...)
	}
	res.Tables = append(res.Tables, t)
	totals := fleet.InstalledTotals(reports, month)
	if len(totals.Products) > 0 {
		pt := table{Title: "Installed setups by product", Header: []string{"Product", "Setups", "Onboarded", "Set up", "Paused", "Spend (USD)"}}
		for _, p := range totals.Products {
			pt.Rows = append(pt.Rows, []cell{key(p.Product), num(p.Setups), num(p.Users.Onboarded), num(p.Users.SetUp), num(p.Users.Paused), money(p.SpendUSD)})
		}
		res.Tables = append(res.Tables, pt)
	}
	if len(reports) == 0 {
		switch {
		case q.Reporting == "stale":
			res.Tables[0].Empty = "No stale setups: every setup reported in the last 24 hours."
		case q.Reporting == "stopped":
			res.Tables[0].Empty = "No stopped setups: every setup's daily run is sending usage."
		case hidden > 0:
			res.Tables[0].Empty = "No installed setups."
		default:
			res.Tables[0].Empty = "No setups report to the fleet yet: add the report: section that bedrock-fleet init prints to a setup's bedrock.yaml, then run bedrock-admin apply."
		}
		return res
	}
	res.Summary = fmt.Sprintf("%s: %s; $%.2f this month.", plural(totals.Setups, "installed setup"), totals.Users.Text(), totals.SpendUSD)
	res.Help = map[string]string{
		"Active":                    "Users who spent at least $0.01 this month, of those onboarded; - when the setup sends no daily usage yet.",
		"Spend (USD)":               "Spend in the month of the setup's last report (MONTH in the CSV).",
		"Forecast":                  "The end of this month at the pace of the complete days so far.",
		"vs " + shortMonth(compare): "This month's tracked spend against last month's through the same day.",
	}
	return res
}

func byUser(reports []fleet.Report, q query) result {
	out := fleet.ListUsers(reports, q.Product, nil)
	res := result{Title: viewTitles["user"], Subtitle: viewSubtitles["user"], CSVHeader: []string{"ACCOUNT", "ID", "EMAIL", "PRODUCT", "KIND", "SET UP", "PAUSED"}}
	t := table{Header: []string{"Account", "ID", "Email", "Product", "Kind", "Set up", "Paused", "Spend (USD)", "Limit (USD)", "Limit used"}}
	if len(q.names) > 0 {
		res.CSVHeader = append([]string{"NAME"}, res.CSVHeader...)
		t.Header = append([]string{"Name"}, t.Header...)
	}
	for _, u := range out.Users {
		if len(q.Status) > 0 && !slices.ContainsFunc(q.Status, func(s string) bool { return userIs(u.Person, s) }) {
			continue
		}
		product := cmp.Or(u.Product, fleet.NoProduct)
		row := []string{u.Account, u.Display(), u.Email, product, u.Kind, yesNo(u.SetUp), yesNo(u.Paused)}
		if len(q.names) > 0 {
			row = append([]string{q.names[u.Account]}, row...)
		}
		cells := make([]cell, len(row), len(row)+3)
		for i, s := range row {
			cells[i] = key(s)
		}
		used := cell{Text: "-", Numeric: true}
		limit := cell{Text: "-", Numeric: true}
		if u.LimitUSD > 0 {
			p := u.SpendUSD / u.LimitUSD * 100
			used, limit = cell{Text: fmt.Sprintf("%.0f%%", p), Numeric: true, SortNum: &p}, money(u.LimitUSD)
			switch {
			case u.Paused:
				used.Class = "bad"
			case nearLimit(u.Person):
				used.Class = "warn"
			}
		}
		t.Rows = append(t.Rows, append(cells, money(u.SpendUSD), limit, used))
		res.CSVRows = append(res.CSVRows, row)
	}
	t.Empty = "No users."
	switch {
	case len(out.Users) == 0 && len(out.CountsOnly) > 0:
		t.Empty = "No users listed: the setups here send counts only (see above)."
	case len(q.Status) > 0:
		t.Empty = "No users with this status."
	case len(q.Accounts) > 0 || len(q.IDs) > 0 || q.Group != "" || q.Product != "":
		t.Empty = "No users match these filters."
	}
	res.Help = map[string]string{
		"Spend (USD)": "This month's spend against the user's budget, from the setup's last report.",
		"Limit used":  fmt.Sprintf("Spend as a share of the user's own monthly limit; near the limit from %d%%.", fleet.NearLimitPercent),
	}
	res.Tables = []table{t}
	if n := len(t.Rows); n > 0 {
		res.Summary = plural(n, "user") + "."
	}
	for _, c := range out.CountsOnly {
		res.Notices = append(res.Notices, notice{Kind: "warn", Text: c.Summary() + ".", Details: c.Setups, More: "Which setups"})
	}
	return res
}

func checkProduct(product string, known []string, when string) error {
	if product != "" && len(known) > 0 && !slices.Contains(known, product) {
		return fmt.Errorf("no setup has users with product %s in %s; known products: %s", product, when, strings.Join(known, ", "))
	}
	return nil
}

func byUsage(reports []fleet.Report, us map[string]*usage.FleetUsage, q query, now time.Time) (result, error) {
	var unsplitEmpty string
	if err := checkProduct(q.Product, fleet.UsageProducts(us), q.Month); err != nil {
		return result{}, err
	}
	start, _ := time.Parse("2006-01", q.Month)
	res := result{Title: viewTitles[q.By], Subtitle: viewSubtitles[q.By]}
	setups, gone := 0, 0
	for _, r := range reports {
		if us[fleet.Key(r.Account, r.ID)] != nil {
			setups++
			if r.Status != fleet.StatusActive {
				gone++
			}
		}
	}
	if setups > 0 {
		res.Summary = plural(setups, "setup") + " sent usage"
		if gone > 0 {
			res.Summary += fmt.Sprintf(" (%d since uninstalled or moved)", gone)
		}
		if t, err := time.Parse(time.RFC3339, fleet.UsageAsOf(us)); err == nil {
			res.Summary += "; AWS billing data up to " + t.UTC().Format("Jan 2 15:04 UTC")
		}
		res.Summary += "."
	}
	switch q.By {
	case "product":
		ps := fleet.UsageByProduct(us, q.pick())
		top := 0.0
		for _, p := range ps {
			top = max(top, p.TrackedUSD)
		}
		t := table{Header: []string{"Product", "Setups", "Active", "Spend (USD)", ""}}
		res.CSVHeader = []string{"PRODUCT", "SETUPS", "ACTIVE", "ONBOARDED", "SPEND (USD)"}
		var active, onboarded int
		var total float64
		for _, p := range ps {
			t.Rows = append(t.Rows, []cell{key(p.Product), num(p.Setups), {Text: fmt.Sprintf("%d/%d", p.ActiveUsers, p.Onboarded), Numeric: true},
				money(p.TrackedUSD), bar(p.TrackedUSD, top)})
			res.CSVRows = append(res.CSVRows, []string{p.Product, fmt.Sprint(p.Setups), fmt.Sprint(p.ActiveUsers), fmt.Sprint(p.Onboarded), usd(p.TrackedUSD)})
			active, onboarded, total = active+p.ActiveUsers, onboarded+p.Onboarded, total+p.TrackedUSD
		}
		if q.Product == "" && len(ps) > 0 {
			t.Foot = []cell{txt("total"), num(setups), {Text: fmt.Sprintf("%d/%d", active, onboarded), Numeric: true}, money(total), txt("")}
		}
		res.Tables = []table{t}
		res.Help = map[string]string{"Active": helpActive, "Spend (USD)": helpSpend}
	case "region", "model":
		name, rows := "Region called from", fleet.UsageByRegion(us, q.Product)
		if q.By == "model" {
			name, rows = "Model", fleet.UsageByModel(us, q.Product)
		}
		top, total := 0.0, 0.0
		for _, x := range rows {
			top, total = max(top, x.TrackedUSD), total+x.TrackedUSD
		}
		t := table{Header: []string{name, "Setups", "Active", "Spend (USD)", "Share", ""}}
		res.CSVHeader = []string{strings.ToUpper(name), "SETUPS", "ACTIVE", "SPEND (USD)", "SHARE (%)"}
		for _, x := range rows {
			share := 0.0
			if total > 0 {
				share = x.TrackedUSD / total * 100
			}
			t.Rows = append(t.Rows, []cell{key(x.Key), num(x.Setups), num(x.ActiveUsers), money(x.TrackedUSD), {Text: fmt.Sprintf("%.1f%%", share), Numeric: true}, bar(x.TrackedUSD, top)})
			res.CSVRows = append(res.CSVRows, []string{x.Key, fmt.Sprint(x.Setups), fmt.Sprint(x.ActiveUsers), usd(x.TrackedUSD), fmt.Sprintf("%.1f", share)})
		}
		res.Tables = []table{t}
		res.Help = map[string]string{"Active": "Users who spent at least $0.01 in the month.", "Spend (USD)": helpSpend}
		if q.By == "region" {
			res.Help[name] = "The region users call Bedrock from, as AWS bills it: with cross-region inference that's the region called, not where the model runs."
		}
		if onlyUnknown(rows, q.By) {
			// One "(unknown)" row isn't a breakdown: the table says why it's empty instead.
			res.Tables[0].Rows, res.CSVRows, unsplitEmpty = nil, nil, unsplitAll(q.By)
		} else if n := unsplitNote(us, q.Product, q.By); n != nil {
			res.Notices = append(res.Notices, *n)
		}
	default:
		ds := fleet.UsageByDay(us, q.Month, q.pick(), now)
		top, partial := 0.0, false
		for _, d := range ds {
			top = max(top, d.TrackedUSD)
		}
		t := table{Header: []string{"Date", "Active", "Spend (USD)", ""}}
		res.CSVHeader = []string{"DATE", "ACTIVE", "SPEND (USD)", "PARTIAL"}
		for _, d := range ds {
			partial = partial || d.Partial
			t.Rows = append(t.Rows, []cell{key(d.Date), num(d.ActiveUsers), {Text: cur(d.TrackedUSD) + partialMark(d.Partial), Numeric: true}, bar(d.TrackedUSD, top)})
			res.CSVRows = append(res.CSVRows, []string{d.Date, fmt.Sprint(d.ActiveUsers), usd(d.TrackedUSD), yesNo(d.Partial)})
		}
		res.Tables = []table{t}
		res.Help = map[string]string{"Active": "Users who spent at least $0.01 that day.", "Spend (USD)": helpSpend}
		if partial {
			res.Help["Spend (USD)"] = helpSpendBilled
		}
	}
	empty := "No usage in " + start.Format("January 2006") + "."
	if q.CallRegion != "" && onlyUnknown(fleet.UsageByRegion(us, q.Product), "region") {
		empty = fmt.Sprintf("No usage called from %s: %s", q.CallRegion, lowerFirst(unsplitAll("region")))
	}
	if len(us) == 0 || !billed(us, reports) {
		empty = "No usage in " + start.Format("January 2006") + " yet."
		if q.Month == now.UTC().Format("2006-01") {
			empty = fmt.Sprintf("No usage in %s yet: AWS bills each day about a day later, and setups send it at 07:00 UTC.", start.Format("January 2006"))
		}
	} else {
		res.Notices = append(res.Notices, usageNotices(reports, us, q.own, q.Month, now, q.names)...)
	}
	for i := range res.Tables {
		res.Tables[i].Empty = cmp.Or(unsplitEmpty, empty)
	}
	return res, nil
}

// onlyUnknown is whether a breakdown by model or region has rows, all of them not split.
func onlyUnknown(rows []fleet.SliceUsage, by string) bool {
	unknown := map[string]string{"model": fleet.UnknownModel, "region": usage.UnknownRegion}[by]
	return len(rows) > 0 && !slices.ContainsFunc(rows, func(x fleet.SliceUsage) bool { return x.Key != unknown })
}

// unsplitAll says that no setup splits its spend by model or region (by), and why.
func unsplitAll(by string) string {
	return fmt.Sprintf("No setup splits its spend by %s. %s", map[string]string{"model": "model", "region": "region called from"}[by], unsplitWhy)
}

func lowerFirst(s string) string { return strings.ToLower(s[:1]) + s[1:] }

func byMonth(reports []fleet.Report, all map[string]map[string]*usage.FleetUsage, q query, now time.Time) (result, error) {
	months := fleet.LastMonths(q.Month, q.Months)
	byMonth := map[string]map[string]*usage.FleetUsage{}
	var known []string
	for _, m := range months {
		byMonth[m] = usageOf(all[m], reports)
		for _, p := range fleet.UsageProducts(byMonth[m]) {
			if !slices.Contains(known, p) {
				known = append(known, p)
			}
		}
	}
	slices.Sort(known)
	if err := checkProduct(q.Product, known, months[0]+" to "+months[len(months)-1]); err != nil {
		return result{}, err
	}
	ms := fleet.UsageByMonth(byMonth, months, q.pick(), now)
	res := result{Title: viewTitles["month"], Subtitle: viewSubtitles["month"], CSVHeader: []string{"MONTH", "SETUPS", "ACTIVE", "ONBOARDED", "SPEND (USD)", "PARTIAL"}}
	top, partial := 0.0, false
	for _, m := range ms {
		top = max(top, m.TrackedUSD)
	}
	t := table{Header: []string{"Month", "Setups", "Active", "Spend (USD)", ""}}
	for _, m := range ms {
		partial = partial || m.Partial
		active := "-"
		if m.Setups > 0 {
			active = fmt.Sprintf("%d/%d", m.ActiveUsers, m.Onboarded)
		}
		t.Rows = append(t.Rows, []cell{key(m.Month), num(m.Setups), {Text: active, Numeric: true}, {Text: cur(m.TrackedUSD) + partialMark(m.Partial), Numeric: true}, bar(m.TrackedUSD, top)})
		res.CSVRows = append(res.CSVRows, []string{m.Month, fmt.Sprint(m.Setups), fmt.Sprint(m.ActiveUsers), fmt.Sprint(m.Onboarded), usd(m.TrackedUSD), yesNo(m.Partial)})
	}
	res.Tables = []table{t}
	res.Help = map[string]string{"Active": helpActive, "Spend (USD)": helpSpend}
	if partial {
		res.Help["Spend (USD)"] = helpSpendBilled
	}
	return res, nil
}

func byGroup(groups []fleet.Group, reports []fleet.Report, us map[string]*usage.FleetUsage, month, cur string, names map[string]string, global bool, viewerAccount, csrf string) result {
	byName := make(map[string]fleet.Group, len(groups))
	var sums []fleet.GroupSummary
	for _, g := range groups {
		byName[g.Name] = g
		sums = append(sums, fleet.SummarizeGroup(g, reports, us, month))
	}
	fleet.SortGroupSummaries(sums)
	sub := fmt.Sprintf("Fleet groups · %s — click a group to open its dashboard.", longMonth(month))
	if month != "" && month != cur {
		sub = fmt.Sprintf("Fleet groups · %s (%s not billed yet) — click a group to open its dashboard.", longMonth(month), longMonth(cur))
	}
	res := result{Title: viewTitles["group"], Subtitle: sub, CSVHeader: []string{"GROUP", "MEMBERS", "ADMINS", "SETUPS", "ONBOARDED", "ACTIVE", "SPEND (USD)"}}
	canPreview := global && csrf != ""
	header := []string{"Group", "Members", "Admins", "Setups", "Onboarded", "Active", "Spend (USD)"}
	if canPreview {
		header = append(header, "")
	}
	t := table{Header: header}
	for _, g := range sums {
		active, csvActive := "-", ""
		if g.Active != nil {
			active, csvActive = fmt.Sprintf("%d/%d", *g.Active, g.Onboarded), fmt.Sprint(*g.Active)
		}
		name := key(g.Group)
		name.Href = "/?group=" + url.QueryEscape(g.Group)
		gi := buildGroupInfo(byName[g.Group], reports, names, global, viewerAccount)
		var memLinks []cellLink
		for _, m := range gi.Members {
			memLinks = append(memLinks, cellLink{Text: m.Label, Href: m.Href, Title: m.Title})
		}
		var admLinks []cellLink
		var csvAdmins []string
		for _, a := range gi.Admins {
			admLinks = append(admLinks, cellLink{Text: a.Label, Copy: a.ARN})
			if a.ARN != "" {
				csvAdmins = append(csvAdmins, a.ARN)
			} else {
				csvAdmins = append(csvAdmins, a.Label)
			}
		}
		memCell := cell{Text: strings.Join(g.Members, ", "), Links: memLinks}
		admCell := cell{Text: strings.Join(csvAdmins, ", "), Links: admLinks}
		if len(admLinks) == 0 {
			admCell = cell{Text: "—", Class: "flat"}
		}
		row := []cell{name, memCell, admCell, num(g.Setups), num(g.Onboarded), {Text: active, Numeric: true}, money(g.SpendUSD)}
		if canPreview {
			row = append(row, cell{Post: &cellPost{
				Action: "/view-as",
				Field:  "group",
				Value:  g.Group,
				CSRF:   csrf,
				Label:  "View as admin",
				Title:  "Preview as group admin of " + g.Group,
			}})
		}
		t.Rows = append(t.Rows, row)
		res.CSVRows = append(res.CSVRows, []string{g.Group, strings.Join(g.Members, ", "), strings.Join(csvAdmins, ", "), fmt.Sprint(g.Setups), fmt.Sprint(g.Onboarded), csvActive, usd(g.SpendUSD)})
	}
	t.Empty = "No groups yet: bedrock-fleet group add makes one."
	res.Tables = []table{t}
	if len(sums) == 0 {
		return res
	}
	inBoth := "Installed setups matched by this group's members; a setup in two groups counts in both."
	res.Help = map[string]string{
		"Members":     "Account/setup rules configured on the group; whole-account rules include every setup in that account.",
		"Admins":      "Group readers who can view this group's setups and usage.",
		"Setups":      inBoth,
		"Onboarded":   inBoth,
		"Spend (USD)": longMonth(month) + " spend. " + inBoth,
		"Active":      "Users who spent at least $0.01 in " + longMonth(month) + ", of those onboarded; - when no setup sends daily usage yet.",
	}
	return res
}

// billed is whether any of the reports' usage files in us has billing data: a cost export read.
// A new month's files have none until AWS bills its first day, about a day later.
func billed(us map[string]*usage.FleetUsage, reports []fleet.Report) bool {
	for _, u := range usageOf(us, reports) {
		if u.AsOf != "" {
			return true
		}
	}
	return false
}

// settleMonth is the month a page shows when none was chosen: the current one, or the month before
// while the current one has no billed usage for reports yet and the month before has. Then the
// hint says so, with a link (href of the month) to the current one.
func settleMonth(all map[string]map[string]*usage.FleetUsage, reports []fleet.Report, cur string, href func(string) string) (string, *notice) {
	prev := prevMonth(cur)
	if billed(all[cur], reports) || !billed(all[prev], reports) {
		return cur, nil
	}
	return prev, settledHint(prev, cur, href(cur))
}

// settledHint says a page shows prev because cur isn't billed yet, with a link (href) to cur.
func settledHint(prev, cur, href string) *notice {
	return &notice{Kind: "hint", Text: fmt.Sprintf("Showing %s · %s's first numbers arrive on the 2nd, as AWS bills each day about a day later ·",
		longMonth(prev), longMonth(cur)), Href: href, Link: "Show " + longMonth(cur)}
}

// withParam is the request's URL with name set to value.
func withParam(u *url.URL, name, value string) string {
	q := u.Query()
	q.Set(name, value)
	return u.Path + "?" + q.Encode()
}

// usageNotices is the one notice about the usage files of reports in month, if any is missing:
// setups without one and setups whose usage stopped, each listed once with why and what to do,
// collapsed under one summary line whatever their number.
func usageNotices(reports []fleet.Report, us, own map[string]*usage.FleetUsage, month string, now time.Time, names map[string]string) []notice {
	cur := now.UTC().Format("2006-01")
	st := fleet.StoppedUsage(reports, us, own, month, now)
	stopped := map[string]bool{}
	for _, x := range st {
		stopped[fleet.Key(x.Account, x.ID)] = true
	}
	var none []string
	for _, r := range reports {
		if r.Status != fleet.StatusActive || us[fleet.Key(r.Account, r.ID)] != nil || len(us) == 0 || stopped[fleet.Key(r.Account, r.ID)] {
			continue
		}
		label := accountLabel(names, r.Account+"/"+r.ID)
		switch {
		case !fleet.SendsUsage(r.Version):
			none = append(none, fmt.Sprintf("%s: bedrock-admin %s doesn't send daily usage; upgrade to %s or later and apply", label, r.Version, fleet.UsageSince))
		case month == cur && fleet.Stale(r, now):
			none = append(none, fmt.Sprintf("%s: hasn't reported since %s; see why on its setup page", label, r.ReportedAt.UTC().Format("Jan 2 15:04 UTC")))
		case month == cur:
			none = append(none, label+": its daily run hasn't sent this month's usage yet; it runs at 07:00 UTC")
		default:
			none = append(none, label+": sent no usage for this month (not installed yet, or reporting was off)")
		}
	}
	byKey := map[string]fleet.Report{}
	for _, r := range reports {
		byKey[fleet.Key(r.Account, r.ID)] = r
	}
	// Stopped setups first: they need someone to act.
	var d []string
	for _, x := range st {
		d = append(d, accountLabel(names, x.Account+"/"+x.ID)+": "+fleet.StoppedWhy(byKey[fleet.Key(x.Account, x.ID)], x.Cause, x.Since))
	}
	d = append(d, none...)
	if len(d) == 0 {
		return nil
	}
	n := notice{Kind: "warn", Text: fmt.Sprintf("Spend for %s is incomplete for %s: %s daily usage is missing or stopped.",
		longMonth(month), plural(len(d), "setup"), map[bool]string{true: "its", false: "their"}[len(d) == 1]), Details: d, More: "Which, and what to do"}
	if len(st) > 0 {
		n.Href, n.Link = "/setups?reporting=stopped", "Stopped setups"
	}
	return []notice{n}
}

// plural is "1 setup" or "3 setups".
func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// unsplit is how many setups of us have spend not split by the view's dimension (model or region).
func unsplit(us map[string]*usage.FleetUsage, product, by string) int {
	n := 0
	for _, u := range us {
		for _, p := range u.Products {
			if (product == "" || p.Product == product) && p.TrackedUSD > 0 && ((by == "model" && p.Models == nil) || (by == "region" && p.Regions == nil)) {
				n++
				break
			}
		}
	}
	return n
}

// unsplitWhy is why usage isn't split by model or by region called from, and when it will be.
const unsplitWhy = "Released bedrock-admin versions (up to 1.6.0) don't send this split yet; it comes with the next release."

// unsplitNote says how many setups of us don't split their spend by model or region (by), and why;
// nil when all do.
func unsplitNote(us map[string]*usage.FleetUsage, product, by string) *notice {
	n := unsplit(us, product, by)
	if n == 0 {
		return nil
	}
	what := map[string]string{"model": "model", "region": "region called from"}[by]
	return &notice{Kind: "info", Text: fmt.Sprintf("%s by %s, so %s spend is under %s. "+unsplitWhy,
		map[bool]string{true: "1 setup doesn't split its usage", false: fmt.Sprintf("%d setups don't split their usage", n)}[n == 1], what,
		map[bool]string{true: "its", false: "their"}[n == 1], map[string]string{"model": fleet.UnknownModel, "region": usage.UnknownRegion}[by])}
}
