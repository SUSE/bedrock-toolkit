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

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// Views are the report's views, as fleet report --by.
var Views = []string{"setup", "group", "user", "region", "model", "product", "day", "month"}

var viewTitles = map[string]string{"setup": "Setups", "user": "Users", "product": "Products", "day": "Spend over time", "month": "Spend over time", "group": "Groups",
	"region": "Regions", "model": "Models"}

// query is a report request's filters.
type query struct {
	By       string
	Accounts []string
	IDs      []string
	Group    string
	Product  string
	Month    string
	Months   int
	Sort     string
	// Dir is asc or desc; empty is the column's default.
	Dir string
	// All shows the uninstalled and moved setups that the setups view hides, as --all does.
	All bool
	// Status keeps the users view's users with any of these statuses (userStatuses); with one, the
	// view lists the users of every account in scope rather than one account's.
	Status []string
	// Reporting is "stale" to keep only the setups that stopped reporting.
	Reporting string
	// names are the configured account names (not a filter).
	names map[string]string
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
	r := query{By: cmp.Or(q.Get("by"), "setup"), Accounts: list(q, "account"), IDs: list(q, "id"), Group: q.Get("group"),
		Product: strings.TrimSpace(q.Get("product")), Month: q.Get("month"), Sort: q.Get("sort"), Dir: q.Get("dir"), Months: 6,
		All: q.Get("all") == "1"}
	if !slices.Contains(Views, r.By) {
		return r, fmt.Errorf("unknown view %q", r.By)
	}
	if r.By == "setup" {
		r.Sort = cmp.Or(r.Sort, "spend")
	}
	if err := checkSort(q); err != nil {
		return r, err
	}
	cur := now.UTC().Format("2006-01")
	if r.Month == "" {
		r.Month = cur
	}
	if !monthRE.MatchString(r.Month) {
		return r, errors.New("month: use YYYY-MM")
	}
	if r.Month > cur {
		return r, errors.New("month: not in the future")
	}
	if oldest := fleet.LastMonths(cur, data.Months)[0]; r.Month < oldest {
		return r, fmt.Errorf("month: the app keeps usage from %s on", oldest)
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
	if r.Reporting != "" && r.Reporting != "stale" {
		return r, errors.New("reporting: stale, or nothing for every setup")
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
	set("month", q.Month, "")
	if q.Months != 6 {
		v.Set("months", strconv.Itoa(q.Months))
	}
	set("sort", q.Sort, map[bool]string{true: "spend"}[q.By == "setup"])
	set("dir", q.Dir, "")
	if q.All && q.By == "setup" {
		v.Set("all", "1")
	}
	if len(q.Status) > 0 {
		v.Set("status", strings.Join(q.Status, ","))
	}
	set("reporting", q.Reporting, "")
	return v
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
	// SortNum is the value the cell sorts by when its text doesn't say it (a time).
	SortNum *float64
	// Key is an identifier (setup, account, email, region, model): kept on one line, cut with an
	// ellipsis when long, with the full text as its tooltip.
	Key bool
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
	Title  string
	Tables []table
	// Summary is the main table's one-line total, under its heading.
	Summary string
	// Help explains columns of the main table, by header, in the header's tooltip.
	Help    map[string]string
	Notices []notice
	// Charts is what Spend over time draws above its table.
	Charts    *chartData
	CSVHeader []string
	CSVRows   [][]string
}

// notice is a message above a page's tables, in the one notice component every page uses.
type notice struct {
	// Kind is "info", "warn" or "error".
	Kind    string   `json:"kind"`
	Text    string   `json:"text"`
	Details []string `json:"details,omitempty"`
}

func info(s string) notice { return notice{Kind: "info", Text: s} }
func warn(s string) notice { return notice{Kind: "warn", Text: s} }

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

// buildView makes the view q asks for, from what the admin may see.
func buildView(v *data.View, q query, now time.Time) (result, error) {
	reports, groups, err := scope(v, q)
	if err != nil {
		return result{}, err
	}
	cur := now.UTC().Format("2006-01")
	switch q.By {
	case "user":
		if len(q.Accounts) == 0 && len(q.Status) == 0 {
			return result{Title: "Users", Notices: []notice{info("Pick an account to list its users, or a status to list such users of every account: like fleet report --by user, the page lists one account's users at a time.")}}, nil
		}
		return byUser(reports, q), nil
	case "product", "region", "model":
		return byUsage(reports, usageOf(v.Usage[q.Month], reports), q, now)
	case "day":
		us := usageOf(v.Usage[q.Month], reports)
		res, err := byUsage(reports, us, q, now)
		if err == nil {
			pick := fleet.Pick{Product: q.Product}
			s := monthSeries(us, q.Month, pick, now)
			compare := prevMonth(q.Month)
			sum := fleet.SummarizeFleet(reports, us, usageOf(v.Usage[compare], reports), q.Month, compare, pick, now)
			res.Charts = &chartData{Series: []series{s}, Forecast: forecastOf(s, q.Month, sum.ForecastUSD, now)}
		}
		return res, err
	case "month":
		res, err := byMonth(reports, v.Usage, q, now)
		if err == nil {
			pick := fleet.Pick{Product: q.Product}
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
		return byGroup(groups, reports, usageOf(v.Usage[cur], reports), cur), nil
	}
	return bySetup(reports, usageOf(v.Usage[cur], reports), usageOf(v.Usage[prevMonth(cur)], reports), q, now), nil
}

// build makes the view and sorts its main table as q asks.
func build(v *data.View, q query, now time.Time) (result, error) {
	res, err := buildView(v, q, now)
	if err != nil {
		return res, err
	}
	return res, sortTable(&res, q)
}

func bySetup(reports []fleet.Report, us, prev map[string]*usage.FleetUsage, q query, now time.Time) result {
	month := now.UTC().Format("2006-01")
	compare := prevMonth(month)
	hidden := 0
	if !q.All {
		reports, hidden = fleet.HideRemoved(reports, month)
	}
	if q.Reporting == "stale" {
		reports = slices.DeleteFunc(slices.Clone(reports), func(r fleet.Report) bool { return !fleet.Stale(r, now) })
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
	res := result{Title: "Fleet report, " + now.UTC().Format("January 2, 2006"),
		CSVHeader: []string{"ACCOUNT", "ID", "REGION", "VERSION", "PRODUCTS", "ONBOARDED", "SET UP", "PAUSED", "ACTIVE", "SPEND (USD)", "FORECAST (USD)", "VS " + compare, "MONTH", "REPORTED", "STATUS"}}
	t := table{Header: []string{"Setup", "Region", "Version", "Products", "Onboarded", "Set up", "Paused", "Active", "Spend (USD)", "Forecast", "vs " + shortMonth(compare), "Reported", "Status"}}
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
		stat := setupStatus(r, now)
		products := strings.Join(fleet.ProductNames(r), ", ")
		t.Rows = append(t.Rows, []cell{{Key: true, Text: r.ID, Sub: accountLabel(q.names, r.Account), Href: "/setups/" + url.PathEscape(r.Account) + "/" + url.PathEscape(r.ID)},
			key(r.Region), key(r.Version), txt(products), num(r.Users.Onboarded),
			num(r.Users.SetUp), num(r.Users.Paused), {Text: active, Numeric: true}, money(r.SpendUSD), {Text: forecast, Numeric: true}, vs,
			reported(now, r.ReportedAt), {Text: stat.Text, Badge: stat.Class}})
		row := []string{r.Account, r.ID, r.Region, r.Version, products, fmt.Sprint(r.Users.Onboarded),
			fmt.Sprint(r.Users.SetUp), fmt.Sprint(r.Users.Paused), csvActive, usd(r.SpendUSD), csvForecast, csvVs, r.Month,
			r.ReportedAt.UTC().Format("2006-01-02 15:04"), r.Status}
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
	if hidden > 0 {
		res.Notices = append(res.Notices, hiddenNote(hidden))
	}
	if len(reports) == 0 {
		switch {
		case q.Reporting == "stale":
			res.Tables[0].Empty = "No stale setups: every setup reported in the last 24 hours."
		case hidden > 0:
			res.Tables[0].Empty = "No installed setups."
		default:
			res.Tables[0].Empty = "No setups report to the fleet yet: add the report: section that bedrock-fleet init prints to a setup's bedrock.yaml, then run bedrock-admin apply."
		}
		return res
	}
	res.Summary = fmt.Sprintf("%d installed setups: %s; $%.2f this month.", totals.Setups, totals.Users.Text(), totals.SpendUSD)
	res.Help = map[string]string{
		"Active":                    "Users who spent at least $0.01 this month, of those onboarded; - when the setup sends no daily usage yet.",
		"Spend (USD)":               "Spend in the month of the setup's last report (MONTH in the CSV).",
		"Forecast":                  "The end of this month at the pace of the complete days so far.",
		"vs " + shortMonth(compare): "This month's tracked spend against last month's through the same day.",
	}
	return res
}

// hiddenNote says how many removed setups the setups view left out.
func hiddenNote(n int) notice {
	return info(fmt.Sprintf("%d uninstalled or moved setups from earlier months are hidden. Tick Show removed setups to include them.", n))
}

func byUser(reports []fleet.Report, q query) result {
	out := fleet.ListUsers(reports, q.Product, nil)
	res := result{Title: "Users", CSVHeader: []string{"ACCOUNT", "ID", "EMAIL", "PRODUCT", "KIND", "SET UP", "PAUSED"}}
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
		row := []string{u.Account, u.ID, u.Email, product, u.Kind, yesNo(u.SetUp), yesNo(u.Paused)}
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
	if len(q.Status) > 0 {
		t.Empty = "No users with this status."
	}
	res.Help = map[string]string{
		"Spend (USD)": "This month's spend against the user's budget, from the setup's last report.",
		"Limit used":  fmt.Sprintf("Spend as a share of the user's own monthly limit; near the limit from %d%%.", fleet.NearLimitPercent),
	}
	res.Tables = []table{t}
	if n := len(t.Rows); n > 0 {
		res.Summary = fmt.Sprintf("%d users.", n)
	}
	for _, n := range out.NotListed {
		res.Notices = append(res.Notices, warn(n+"."))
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
	if err := checkProduct(q.Product, fleet.UsageProducts(us), q.Month); err != nil {
		return result{}, err
	}
	start, _ := time.Parse("2006-01", q.Month)
	res := result{Title: "Fleet usage in " + start.Format("January 2006")}
	if q.Product != "" {
		res.Title += ", product " + q.Product
	}
	var noData []string
	setups := 0
	for _, r := range reports {
		if us[fleet.Key(r.Account, r.ID)] != nil {
			setups++
		} else if r.Status == fleet.StatusActive {
			noData = append(noData, r.Account+"/"+r.ID)
		}
	}
	if t, err := time.Parse(time.RFC3339, fleet.UsageAsOf(us)); err == nil {
		res.Summary = fmt.Sprintf("%d setups; cost export as of %s.", setups, t.UTC().Format("Jan 2 15:04 MST"))
	}
	switch q.By {
	case "product":
		ps := fleet.UsageByProduct(us, fleet.Pick{Product: q.Product})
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
			res.Help[name] = "The region users call Bedrock from, from billing: with cross-region inference AWS bills the region called from, not where the model runs."
			res.Notices = append(res.Notices, info("Reports from bedrock-admin apply don't read the cost export: their setups appear once their daily report runs."))
		}
	default:
		ds := fleet.UsageByDay(us, q.Month, fleet.Pick{Product: q.Product}, now)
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
	if len(us) == 0 {
		res.Notices = append(res.Notices, warn(fmt.Sprintf("No setup sent daily usage for %s yet: setups send it daily at 07:00 UTC.", q.Month)))
	}
	if len(noData) > 0 {
		res.Notices = append(res.Notices, warn(fmt.Sprintf("No daily data from %s (older version, reporting off, or the daily run hasn't happened yet).", strings.Join(noData, ", "))))
	}
	for i := range res.Tables {
		res.Tables[i].Empty = "No usage in " + start.Format("January 2006") + "."
	}
	return res, nil
}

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
	ms := fleet.UsageByMonth(byMonth, months, fleet.Pick{Product: q.Product}, now)
	res := result{Title: "Fleet usage per month", CSVHeader: []string{"MONTH", "SETUPS", "ACTIVE", "ONBOARDED", "SPEND (USD)", "PARTIAL"}}
	if q.Product != "" {
		res.Title += ", product " + q.Product
	}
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

func byGroup(groups []fleet.Group, reports []fleet.Report, us map[string]*usage.FleetUsage, month string) result {
	var sums []fleet.GroupSummary
	for _, g := range groups {
		sums = append(sums, fleet.SummarizeGroup(g, reports, us, month))
	}
	fleet.SortGroupSummaries(sums)
	res := result{Title: "Fleet report by group", CSVHeader: []string{"GROUP", "MEMBERS", "SETUPS", "ONBOARDED", "ACTIVE", "SPEND (USD)"}}
	t := table{Header: []string{"Group", "Members", "Setups", "Onboarded", "Active", "Spend (USD)"}}
	for _, g := range sums {
		active, csvActive := "-", ""
		if g.Active != nil {
			active, csvActive = fmt.Sprintf("%d/%d", *g.Active, g.Onboarded), fmt.Sprint(*g.Active)
		}
		t.Rows = append(t.Rows, []cell{key(g.Group), num(len(g.Members)), num(g.Setups), num(g.Onboarded), {Text: active, Numeric: true}, money(g.SpendUSD)})
		res.CSVRows = append(res.CSVRows, []string{g.Group, fmt.Sprint(len(g.Members)), fmt.Sprint(g.Setups), fmt.Sprint(g.Onboarded), csvActive, usd(g.SpendUSD)})
	}
	t.Empty = "No groups yet: bedrock-fleet group add makes one."
	res.Tables = []table{t}
	if len(sums) == 0 {
		return res
	}
	inBoth := "Counts the group's installed setups this month; a setup in two groups counts in both."
	res.Help = map[string]string{"Setups": inBoth, "Onboarded": inBoth, "Spend (USD)": "This month's spend. " + inBoth,
		"Active": "Users who spent at least $0.01 this month, of those onboarded; - when no setup sends daily usage yet."}
	return res
}
