package admincli

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// fleetQuery is what fleet report shows: the view and its filters.
type fleetQuery struct {
	By, Product, CallRegion, Month, Compare string
	Months                                  int
	MonthsSet                               bool
}

func (q fleetQuery) pick() fleet.Pick {
	return fleet.Pick{Product: q.Product, CallRegion: q.CallRegion}
}

// titleFilters is the title's tail naming the product and region filters.
func (q fleetQuery) titleFilters() string {
	s := ""
	if q.Product != "" {
		s += ", product " + q.Product
	}
	if q.CallRegion != "" {
		s += ", called from " + q.CallRegion
	}
	return s
}

var regionName = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)

func checkFleetUsageFlags(q fleetQuery, now time.Time) error {
	by := q.By
	switch by {
	case "setup", "product", "day", "month", "region", "model", "user", "group":
	default:
		return fmt.Errorf("--by must be setup, product, day, month, region, model, user or group (got %q)", by)
	}
	if (by == "setup" || by == "group") && q.Product != "" {
		return errors.New("--product goes with --by product, day, month, region, model or user")
	}
	if (by == "setup" || by == "user" || by == "group") && q.Month != "" {
		return errors.New("--month goes with --by product, day, month, region or model")
	}
	if q.MonthsSet && by != "month" && by != "model" {
		return errors.New("--months goes with --by month or model")
	}
	if q.Months < 1 || q.Months > 24 {
		return fmt.Errorf("--months must be 1 to 24 (got %d)", q.Months)
	}
	thisMonth := now.Format("2006-01")
	if q.Month != "" {
		if _, err := time.Parse("2006-01", q.Month); err != nil {
			return fmt.Errorf("--month must be YYYY-MM (got %q)", q.Month)
		}
		if q.Month > thisMonth {
			return fmt.Errorf("--month %s is in the future", q.Month)
		}
	}
	if q.CallRegion != "" {
		if by == "model" || by == "user" || by == "group" {
			return errors.New("--call-region goes with --by setup, product, day, month or region: the daily usage doesn't split models by region")
		}
		if q.CallRegion != usage.UnknownRegion && !regionName.MatchString(q.CallRegion) {
			return fmt.Errorf("--call-region must be a region such as us-west-2, or %s (got %q)", usage.UnknownRegion, q.CallRegion)
		}
	}
	if q.Compare != "" {
		switch by {
		case "setup", "product", "day", "region", "model", "group":
		default:
			return errors.New("--compare goes with --by setup, product, day, region, model or group")
		}
		if q.MonthsSet {
			return errors.New("--compare adds one month; --months already shows each month")
		}
		if _, err := time.Parse("2006-01", q.Compare); err != nil {
			return fmt.Errorf("--compare must be YYYY-MM (got %q)", q.Compare)
		}
		if m := cmpOr(q.Month, thisMonth); q.Compare >= m {
			return fmt.Errorf("--compare %s must be before %s", q.Compare, m)
		}
	}
	return nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// checkCallRegion fails when region is set and no usage of uss has it, naming the known ones.
func checkCallRegion(region string, uss ...map[string]*usage.FleetUsage) error {
	if region == "" {
		return nil
	}
	known := map[string]bool{}
	for _, us := range uss {
		for _, r := range fleet.UsageByRegion(us, "") {
			known[r.Key] = true
		}
	}
	if len(known) == 0 || known[region] {
		return nil
	}
	return fmt.Errorf("no usage called from %s; known regions: %s", region, strings.Join(slices.Sorted(maps.Keys(known)), ", "))
}

// prevMonth is the month before month (YYYY-MM).
func prevMonth(month string) string {
	t, _ := time.Parse("2006-01", month)
	return t.AddDate(0, -1, 0).Format("2006-01")
}

func monthName(month string) string {
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return month
	}
	return t.Format("January 2006")
}

func shortMonth(month string) string {
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return month
	}
	return t.Format("Jan 2006")
}

// compareHead is the column of the compare month: its spend, through day of it when not 0.
func compareHead(compare string, through int) string {
	h := strings.ToUpper(shortMonth(compare))
	if through > 0 {
		h += fmt.Sprintf(" 1-%d", through)
	}
	return h + " (USD)"
}

func compareNote(compare string, through int) string {
	if through > 0 {
		return fmt.Sprintf("%s: the spend of its days 1 to %d, to compare with this month so far; CHANGE is against it.", shortMonth(compare), through)
	}
	return fmt.Sprintf("%s: the spend of that month; CHANGE is against it.", shortMonth(compare))
}

func writeCompareNote(a *App, compare string, through int) {
	if compare != "" {
		a.printf("%s\n", compareNote(compare, through))
	}
}

// changeText is a percent change, or "-" without one.
func changeText(p *float64) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%+.1f%%", *p)
}

func usdOr(v *float64, none string) string {
	if v == nil {
		return none
	}
	return usd(*v)
}

// fleetSummaryLines is the summary block of fleet report: the month so far, users and setups.
func fleetSummaryLines(s fleet.Summary, now time.Time) []string {
	day := min(fleet.CompareDay(s.Month, now), fleet.DaysIn(s.Month))
	head := fmt.Sprintf("%s so far: day %d of %d", monthName(s.Month), day, fleet.DaysIn(s.Month))
	spend := fmt.Sprintf("$%.2f tracked", s.SpendUSD)
	if s.ForecastUSD != nil {
		spend += fmt.Sprintf(", forecast $%.2f by the end of the month", *s.ForecastUSD)
	} else if s.NoUsage < s.Setups {
		spend += ", forecast after the first full day"
	}
	if s.Compare != "" && s.CompareToDateUSD != nil && s.CompareUSD != nil {
		c, _ := time.Parse("2006-01", s.Compare)
		spend += fmt.Sprintf("; %s 1-%d: $%.2f (%s), all of %s: $%.2f", c.Format("Jan"), day, *s.CompareToDateUSD,
			usage.ChangeText(s.SpendUSD, *s.CompareToDateUSD), c.Format("January"), *s.CompareUSD)
	}
	users := fmt.Sprintf("%d active", s.ActiveUsers)
	if s.CompareActiveUsers != nil {
		c, _ := time.Parse("2006-01", s.Compare)
		users += fmt.Sprintf(" (%d in %s)", *s.CompareActiveUsers, c.Format("January"))
	}
	users += fmt.Sprintf(", %d onboarded, %d near their limit, %d paused", s.Onboarded, s.NearLimit, s.Paused)
	setups := fmt.Sprintf("%d installed in %d accounts", s.Setups, s.Accounts)
	if s.Regions > 0 {
		setups += fmt.Sprintf(", called from %d regions", s.Regions)
	}
	if s.Stale > 0 {
		setups += fmt.Sprintf("; %d stale (no report for over a day)", s.Stale)
	}
	if s.NoUsage > 0 {
		setups += fmt.Sprintf("; %d without daily usage", s.NoUsage)
	}
	return []string{head, "Spend   " + spend, "Users   " + users, "Setups  " + setups}
}

func writeFleetSummary(a *App, s fleet.Summary, now time.Time) {
	lines := fleetSummaryLines(s, now)
	a.printf("%s\n", lines[0])
	for _, l := range lines[1:] {
		a.printf("  %s\n", l)
	}
	a.printf("\n")
}

// fleetSetupStats is the summary and each setup's stats (by Key) of the setups view.
func fleetSetupStats(reports []fleet.Report, us, prev map[string]*usage.FleetUsage, compare string, pick fleet.Pick, now time.Time) (fleet.Summary, map[string]fleet.SetupStats) {
	month := now.UTC().Format("2006-01")
	stats := map[string]fleet.SetupStats{}
	for _, r := range reports {
		k := fleet.Key(r.Account, r.ID)
		stats[k] = fleet.StatsOf(r, us[k], prev[k], month, compare, pick, now)
	}
	return fleet.SummarizeFleet(reports, us, prev, month, compare, pick, now), stats
}

// FleetSlicesJSON is fleet report --by region as JSON.
type FleetSlicesJSON struct {
	Month      string             `json:"month"`
	Product    string             `json:"product,omitempty"`
	CallRegion string             `json:"call_region,omitempty"`
	Regions    []fleet.SliceUsage `json:"regions"`
	// Compare is the --compare month: CompareRegions its spend, through CompareThrough when Month
	// is the current month.
	Compare        string             `json:"compare,omitempty"`
	CompareThrough int                `json:"compare_through_day,omitempty"`
	CompareRegions []fleet.SliceUsage `json:"compare_regions,omitempty"`
}

const regionNote = "REGION: where users called Bedrock from, as billed. With cross-region inference the model may run in another region."

// writeFleetRegions prints the setups' usage of q.Month per region called from.
func writeFleetRegions(a *App, q fleetQuery, reports []fleet.Report, us, prev map[string]*usage.FleetUsage, now time.Time) error {
	if err := checkCallRegion(q.CallRegion, us, prev); err != nil {
		return err
	}
	keep := func(rs []fleet.SliceUsage) []fleet.SliceUsage {
		return slices.DeleteFunc(rs, func(r fleet.SliceUsage) bool { return q.CallRegion != "" && r.Key != q.CallRegion })
	}
	out := FleetSlicesJSON{Month: q.Month, Product: q.Product, CallRegion: q.CallRegion, Regions: keep(fleet.UsageByRegion(us, q.Product)), Compare: q.Compare}
	if q.Compare != "" {
		through := fleet.CompareDay(q.Month, now)
		out.CompareRegions = keep(fleet.UsageByRegion(fleet.Through(prev, through), q.Product))
		if through < 31 {
			out.CompareThrough = through
		}
	}
	if a.JSON {
		return cli.WriteJSON(a.Out, out)
	}
	title := "Fleet usage by region called from, " + monthName(q.Month) + q.titleFilters()
	rows, bars := sliceRows("REGION", out.Regions, out.Compare, out.CompareThrough, out.CompareRegions, !a.sharing())
	notes := []string{regionNote, "ACTIVE: users who spent at least $0.01 there in the month; a user calling from two regions counts in both.",
		usage.UnknownRegion + ": usage files from versions that didn't record the region."}
	if out.Compare != "" {
		notes = append(notes, compareNote(out.Compare, out.CompareThrough))
	}
	if a.sharing() {
		return a.writeShare(title, []shareTable{{Header: rows[0], Rows: rows[1:]}}, notes)
	}
	a.printf("%s\n\n", title)
	if len(out.Regions) == 0 && len(out.CompareRegions) == 0 {
		a.printf("No tracked spend.\n")
		writeOldDefaultProduct(a, reports)
		return nil
	}
	usage.WriteTable(a.Out, rows, bars)
	a.printf("\n%s\n", strings.Join(notes, "\n"))
	return nil
}

// sliceRows is a region or model table: key, setups, active, spend, and with compare, the compare
// month's spend and the change; text adds a total row and bars.
func sliceRows(title string, rows []fleet.SliceUsage, compare string, through int, cmp []fleet.SliceUsage, text bool) (out [][]string, bars []string) {
	head := []string{title, "SETUPS", "ACTIVE", "SPEND (USD)"}
	if compare != "" {
		head = append(head, compareHead(compare, through), "CHANGE")
	}
	was := map[string]float64{}
	for _, c := range cmp {
		was[c.Key] = c.TrackedUSD
	}
	top, total, wasTotal := 0.0, 0.0, 0.0
	for _, r := range rows {
		top, total = max(top, r.TrackedUSD), total+r.TrackedUSD
	}
	out, bars = [][]string{head}, []string{""}
	line := func(key string, setups, active string, now, w float64) []string {
		l := []string{key, setups, active, usd(now)}
		if compare != "" {
			l = append(l, usd(w), usage.ChangeText(now, w))
		}
		return l
	}
	for _, r := range rows {
		out, bars = append(out, line(r.Key, fmt.Sprint(r.Setups), fmt.Sprint(r.ActiveUsers), r.TrackedUSD, was[r.Key])),
			append(bars, usage.Bar(r.TrackedUSD, top, fleetBarWidth))
	}
	for _, c := range cmp {
		wasTotal += c.TrackedUSD
		if !slices.ContainsFunc(rows, func(r fleet.SliceUsage) bool { return r.Key == c.Key }) {
			out, bars = append(out, line(c.Key, "0", "0", 0, c.TrackedUSD)), append(bars, "")
		}
	}
	if text && len(out) > 2 {
		out, bars = append(out, line("total", "", "", round2(total), round2(wasTotal))), append(bars, "")
	}
	return out, bars
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }

// FleetModelsJSON is fleet report --by model as JSON: the models' ranks in each month of Ranking
// (with --compare, the compare month first, through CompareThrough when the month is the
// current one).
type FleetModelsJSON struct {
	Product        string        `json:"product,omitempty"`
	Compare        string        `json:"compare,omitempty"`
	CompareThrough int           `json:"compare_through_day,omitempty"`
	Ranking        fleet.Ranking `json:"ranking"`
}

// writeFleetModels prints the models by spend in the last month of out.Ranking, with their rank in
// each month and their move.
func writeFleetModels(a *App, out FleetModelsJSON) error {
	if a.JSON {
		return cli.WriteJSON(a.Out, out)
	}
	periods := out.Ranking.Periods
	last := len(periods) - 1
	title := "Models by spend, " + monthName(periods[last])
	if len(periods) > 1 && out.Compare == "" {
		title = fmt.Sprintf("Models by spend, %s to %s", shortMonth(periods[0]), shortMonth(periods[last]))
	}
	if out.Product != "" {
		title += ", product " + out.Product
	}
	head := []string{"RANK", "MODEL", "SPEND (USD)", "SHARE", "ACTIVE"}
	if out.Compare != "" {
		head = append(head, compareHead(out.Compare, out.CompareThrough), "CHANGE")
	} else if len(periods) > 1 {
		for _, p := range periods[:last] {
			head = append(head, strings.ToUpper(shortMonth(p)))
		}
	}
	if len(periods) > 1 {
		head = append(head, "MOVE")
	}
	top := 0.0
	for _, m := range out.Ranking.Models {
		top = max(top, m.Periods[last].TrackedUSD)
	}
	rows, bars := [][]string{head}, []string{""}
	for _, m := range out.Ranking.Models {
		p := m.Periods[last]
		row := []string{rankText(p.Rank), m.Model, usd(p.TrackedUSD), fmt.Sprintf("%.1f%%", p.SharePercent), fmt.Sprint(p.ActiveUsers)}
		if out.Compare != "" {
			row = append(row, usd(m.Periods[0].TrackedUSD), usage.ChangeText(p.TrackedUSD, m.Periods[0].TrackedUSD))
		} else if len(periods) > 1 {
			for _, q := range m.Periods[:last] {
				row = append(row, rankText(q.Rank))
			}
		}
		if len(periods) > 1 {
			row = append(row, moveText(m))
		}
		rows, bars = append(rows, row), append(bars, usage.Bar(p.TrackedUSD, top, fleetBarWidth))
	}
	notes := []string{"RANK: by spend in " + shortMonth(periods[last]) + "; - for no spend. SHARE: of that month's tracked spend.",
		"ACTIVE: users who spent at least $0.01 on the model, counted once per setup."}
	if len(periods) > 1 {
		notes = append(notes, "MOVE: places up or down since "+shortMonth(periods[last-1])+"; new: no spend then.")
	}
	if out.Compare != "" {
		notes = append(notes, compareNote(out.Compare, out.CompareThrough))
	}
	notes = append(notes, fleet.UnknownModel+": usage files from versions that didn't record the model.")
	if a.sharing() {
		return a.writeShare(title, []shareTable{{Header: rows[0], Rows: rows[1:]}}, notes)
	}
	a.printf("%s\n\n", title)
	if len(out.Ranking.Models) == 0 {
		a.printf("No tracked spend.\n")
		return nil
	}
	usage.WriteTable(a.Out, rows, bars)
	a.printf("\n%s\n", strings.Join(notes, "\n"))
	return nil
}

func rankText(r int) string {
	if r == 0 {
		return "-"
	}
	return fmt.Sprintf("#%d", r)
}

// moveText is a model's move in its last period: up 2, down 1, same, new or gone.
func moveText(m fleet.ModelRank) string {
	n := len(m.Periods)
	switch {
	case m.Change == nil || n < 2:
		return "-"
	case m.Periods[n-2].Rank == 0:
		return "new"
	case m.Periods[n-1].Rank == 0:
		return "gone"
	case *m.Change > 0:
		return fmt.Sprintf("up %d", *m.Change)
	case *m.Change < 0:
		return fmt.Sprintf("down %d", -*m.Change)
	}
	return "same"
}
