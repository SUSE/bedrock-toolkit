package fleetcli

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// fleetBarWidth is the width of the largest bar in fleet usage views.
const fleetBarWidth = 24

// FleetUsageJSON is fleet report --by product or day as JSON.
type FleetUsageJSON struct {
	Month      string `json:"month"`
	Product    string `json:"product,omitempty"`
	CallRegion string `json:"call_region,omitempty"`
	AsOf       string `json:"as_of,omitempty"`
	// Setups sent daily usage for the month; NoData didn't.
	Setups   []string             `json:"setups"`
	NoData   []string             `json:"no_daily_data"`
	Products []fleet.ProductUsage `json:"products,omitempty"`
	Days     []fleet.DayUsage     `json:"days,omitempty"`
	// ForecastUSD is the end-of-month spend, with --by day.
	ForecastUSD *float64 `json:"forecast_usd,omitempty"`
	// Compare is the --compare month: CompareProducts its products through the same day of the month
	// (CompareThrough) when Month is the current one, CompareDays its days.
	Compare         string               `json:"compare,omitempty"`
	CompareThrough  int                  `json:"compare_through_day,omitempty"`
	CompareProducts []fleet.ProductUsage `json:"compare_products,omitempty"`
	CompareDays     []fleet.DayUsage     `json:"compare_days,omitempty"`
}

// writeFleetUsage prints the setups' daily usage of q.Month per product or per day; prev is the
// --compare month's usage (nil without).
func writeFleetUsage(a *App, q fleetQuery, reports []fleet.Report, us, prev map[string]*usage.FleetUsage, now time.Time) error {
	if q.Product != "" && len(us) > 0 && !slices.Contains(fleet.UsageProducts(us), q.Product) {
		return fmt.Errorf("no setup has users with product %s in %s; known products: %s", q.Product, q.Month,
			strings.Join(fleet.UsageProducts(us), ", "))
	}
	if err := checkCallRegion(q.CallRegion, us, prev); err != nil {
		return err
	}
	month := q.Month
	out := FleetUsageJSON{Month: month, Product: q.Product, CallRegion: q.CallRegion, AsOf: fleet.UsageAsOf(us), Setups: []string{}, NoData: []string{},
		Compare: q.Compare}
	for _, r := range reports {
		name := r.Account + "/" + r.Display()
		if us[fleet.Key(r.Account, r.ID)] != nil {
			out.Setups = append(out.Setups, name)
		} else if r.Status == fleet.StatusActive {
			out.NoData = append(out.NoData, name)
		}
	}
	through := fleet.CompareDay(month, now)
	if q.By == "product" {
		out.Products = fleet.UsageByProduct(us, q.pick())
		if q.Compare != "" {
			out.CompareProducts = fleet.UsageByProduct(fleet.Through(prev, through), q.pick())
			if through < 31 {
				out.CompareThrough = through
			}
		}
	} else {
		out.Days = fleet.UsageByDay(us, month, q.pick(), now)
		out.ForecastUSD = fleet.Forecast(month, out.Days, now)
		if q.Compare != "" {
			out.CompareDays = fleet.UsageByDay(prev, q.Compare, q.pick(), now)
		}
	}
	if a.JSON {
		return cli.WriteJSON(a.Out, out)
	}
	title := "Fleet usage in " + monthName(month) + q.titleFilters()
	asOf := "no daily data"
	if t, err := time.Parse(time.RFC3339, out.AsOf); err == nil {
		asOf = "AWS billing data up to " + t.UTC().Format("Jan 2 15:04 MST")
	}
	if a.sharing() {
		return writeFleetUsageShare(a, q, title, asOf, out)
	}
	a.Printf("%s (%d setups, %s)\n", title, len(out.Setups), asOf)
	if len(us) == 0 {
		a.Printf("No setup sent daily usage for %s yet: setups send it daily at 07:00 UTC once applied with this version.\n", month)
		writeNoData(a, out.NoData)
		return nil
	}
	if q.By == "product" {
		rows, bars := fleetProductRows(out, q.Product == "", true)
		usage.WriteTable(a.Out, rows, bars)
		a.Printf("ACTIVE: users who spent at least $0.01 in the month, of those onboarded. SPEND is tracked spend of personal roles.\n")
		writeCompareNote(a, out.Compare, out.CompareThrough)
	} else {
		rows, bars, partial := fleetDayRows(out, true)
		usage.WriteTable(a.Out, rows, bars)
		if out.ForecastUSD != nil && month == now.Format("2006-01") {
			a.Printf("Forecast for the end of %s: $%.2f, at the pace of the complete days.\n", monthName(month), *out.ForecastUSD)
		}
		a.Printf("ACTIVE: users who spent at least $0.01 that day. SPEND is tracked spend of personal roles.\n")
		if out.Compare != "" {
			a.Printf("%s: that month's cumulative spend on the same day of the month.\n", strings.ToUpper(shortMonth(out.Compare)))
		}
		if partial {
			a.Printf("* still being billed: AWS adds spend up to a day late.\n")
		}
	}
	writeNoData(a, out.NoData)
	writeOldDefaultProduct(a, reports)
	return nil
}

// fleetProductRows is the --by product table: with text, ACTIVE as active/onboarded and a total
// row when all products show; bars are the text's bars.
func fleetProductRows(out FleetUsageJSON, total, text bool) (rows [][]string, bars []string) {
	head := []string{"PRODUCT", "SETUPS", "ACTIVE", "SPEND (USD)"}
	if !text {
		head = []string{"PRODUCT", "SETUPS", "ACTIVE", "ONBOARDED", "SPEND (USD)"}
	}
	if out.Compare != "" {
		head = append(head, compareHead(out.Compare, out.CompareThrough), "CHANGE")
	}
	was := map[string]float64{}
	for _, p := range out.CompareProducts {
		was[p.Product] = p.TrackedUSD
	}
	top, sum, wasSum := 0.0, fleet.ProductUsage{Product: "total", Setups: len(out.Setups)}, 0.0
	for _, p := range out.Products {
		top = max(top, p.TrackedUSD)
	}
	rows, bars = [][]string{head}, []string{""}
	row := func(p fleet.ProductUsage, was float64) []string {
		r := []string{p.Product, fmt.Sprint(p.Setups), fmt.Sprintf("%d/%d", p.ActiveUsers, p.Onboarded), usd(p.TrackedUSD)}
		if !text {
			r = []string{p.Product, fmt.Sprint(p.Setups), fmt.Sprint(p.ActiveUsers), fmt.Sprint(p.Onboarded), usd(p.TrackedUSD)}
		}
		if out.Compare != "" {
			r = append(r, usd(was), usage.ChangeText(p.TrackedUSD, was))
		}
		return r
	}
	for _, p := range out.Products {
		rows, bars = append(rows, row(p, was[p.Product])), append(bars, usage.Bar(p.TrackedUSD, top, fleetBarWidth))
		sum.ActiveUsers, sum.Onboarded, sum.TrackedUSD = sum.ActiveUsers+p.ActiveUsers, sum.Onboarded+p.Onboarded, sum.TrackedUSD+p.TrackedUSD
	}
	for _, p := range out.CompareProducts {
		wasSum += p.TrackedUSD
		if !slices.ContainsFunc(out.Products, func(n fleet.ProductUsage) bool { return n.Product == p.Product }) {
			rows, bars = append(rows, row(fleet.ProductUsage{Product: p.Product}, p.TrackedUSD)), append(bars, "")
		}
	}
	if total && len(out.Products) > 0 {
		sum.TrackedUSD = float64(int64(sum.TrackedUSD*100+0.5)) / 100
		rows, bars = append(rows, row(sum, float64(int64(wasSum*100+0.5))/100)), append(bars, "")
	}
	return rows, bars
}

// fleetDayRows is the --by day table, with a cumulative column and, with --compare, the compare
// month's cumulative spend on the same day; text marks partial days with *.
func fleetDayRows(out FleetUsageJSON, text bool) (rows [][]string, bars []string, partial bool) {
	head := []string{"DATE", "ACTIVE", "SPEND (USD)", "CUMULATIVE"}
	if !text {
		head = append(head, "PARTIAL")
	}
	if out.Compare != "" {
		head = append(head, strings.ToUpper(shortMonth(out.Compare)))
	}
	top := 0.0
	for _, d := range out.Days {
		top = max(top, d.TrackedUSD)
	}
	cum := fleet.Cumulative(out.Days)
	rows, bars = [][]string{head}, []string{""}
	for i, d := range out.Days {
		spend := usd(d.TrackedUSD)
		if text {
			mark := " "
			if d.Partial {
				mark, partial = "*", true
			}
			spend += mark
		}
		r := []string{d.Date, fmt.Sprint(d.ActiveUsers), spend, usd(cum[i])}
		if !text {
			r = append(r, yes(d.Partial))
		}
		if out.Compare != "" {
			r = append(r, usd(fleet.ToDay(out.CompareDays, i+1)))
		}
		rows, bars = append(rows, r), append(bars, usage.Bar(d.TrackedUSD, top, fleetBarWidth))
	}
	return rows, bars, partial
}

func writeNoData(a *App, names []string) {
	if len(names) > 0 {
		a.Printf("No daily data from %s (older version, reporting off, or the daily run hasn't happened yet).\n", strings.Join(names, ", "))
	}
}

// FleetMonthsJSON is fleet report --by month as JSON.
type FleetMonthsJSON struct {
	Product    string             `json:"product,omitempty"`
	CallRegion string             `json:"call_region,omitempty"`
	Months     []fleet.MonthUsage `json:"months"`
}

// writeFleetMonths prints the setups' usage per month of months, oldest first.
func writeFleetMonths(a *App, q fleetQuery, months []string, reports []fleet.Report, byMonth map[string]map[string]*usage.FleetUsage, now time.Time) error {
	product := q.Product
	if err := checkCallRegion(q.CallRegion, slices.Collect(maps.Values(byMonth))...); err != nil {
		return err
	}
	if product != "" {
		known := map[string]bool{}
		for _, us := range byMonth {
			for _, p := range fleet.UsageProducts(us) {
				known[p] = true
			}
		}
		if len(known) > 0 && !known[product] {
			return fmt.Errorf("no setup has users with product %s in %s to %s; known products: %s", product, months[0], months[len(months)-1],
				strings.Join(slices.Sorted(maps.Keys(known)), ", "))
		}
	}
	out := FleetMonthsJSON{Product: product, CallRegion: q.CallRegion, Months: fleet.UsageByMonth(byMonth, months, q.pick(), now)}
	if a.JSON {
		return cli.WriteJSON(a.Out, out)
	}
	title := "Fleet usage per month" + q.titleFilters()
	if a.sharing() {
		rows := [][]string{}
		for _, m := range out.Months {
			rows = append(rows, []string{m.Month, fmt.Sprint(m.Setups), fmt.Sprint(m.ActiveUsers), fmt.Sprint(m.Onboarded), usd(m.TrackedUSD), yes(m.Partial)})
		}
		return a.writeShare(title, []shareTable{{Header: []string{"MONTH", "SETUPS", "ACTIVE", "ONBOARDED", "SPEND (USD)", "PARTIAL"}, Rows: rows}}, []string{
			"ACTIVE: users who spent at least $0.01 in the month. SPEND is tracked spend of personal roles.",
			"PARTIAL: the current month, still being billed.",
		})
	}
	a.Printf("%s\n\n", title)
	top, partial := 0.0, false
	for _, m := range out.Months {
		top = max(top, m.TrackedUSD)
	}
	rows, bars := [][]string{{"MONTH", "SETUPS", "ACTIVE", "SPEND (USD)"}}, []string{""}
	for _, m := range out.Months {
		mark := " "
		if m.Partial {
			mark, partial = "*", true
		}
		active := "-"
		if m.Setups > 0 {
			active = fmt.Sprintf("%d/%d", m.ActiveUsers, m.Onboarded)
		}
		rows = append(rows, []string{m.Month, fmt.Sprint(m.Setups), active, fmt.Sprintf("%.2f", m.TrackedUSD) + mark})
		bars = append(bars, usage.Bar(m.TrackedUSD, top, fleetBarWidth))
	}
	usage.WriteTable(a.Out, rows, bars)
	a.Printf("\nACTIVE: users who spent at least $0.01 in the month, of those onboarded; - when no setup sent daily usage that month.\n")
	a.Printf("SPEND is tracked spend of personal roles. Setups send daily usage from v1.2.0 on.\n")
	if partial {
		a.Printf("* this month, still being billed.\n")
	}
	writeOldDefaultProduct(a, reports)
	return nil
}

// writeFleetUsageShare prints fleet report --by product or day as csv or markdown.
func writeFleetUsageShare(a *App, q fleetQuery, title, asOf string, out FleetUsageJSON) error {
	notes := []string{fmt.Sprintf("%d setups sent daily usage; %s.", len(out.Setups), asOf)}
	if len(out.NoData) > 0 {
		notes = append(notes, "No daily data from "+strings.Join(out.NoData, ", ")+".")
	}
	if q.By == "product" {
		rows, _ := fleetProductRows(out, q.Product == "", false)
		notes = append(notes, "ACTIVE: users who spent at least $0.01 in the month. SPEND is tracked spend of personal roles.")
		if out.Compare != "" {
			notes = append(notes, compareNote(out.Compare, out.CompareThrough))
		}
		return a.writeShare(title, []shareTable{{Header: rows[0], Rows: rows[1:]}}, notes)
	}
	rows, _, _ := fleetDayRows(out, false)
	notes = append(notes, "ACTIVE: users who spent at least $0.01 that day. SPEND is tracked spend of personal roles.",
		"PARTIAL: still being billed; AWS adds spend up to a day late.")
	if out.ForecastUSD != nil {
		notes = append(notes, fmt.Sprintf("Forecast for the end of the month: $%.2f.", *out.ForecastUSD))
	}
	return a.writeShare(title, []shareTable{{Header: rows[0], Rows: rows[1:]}}, notes)
}
