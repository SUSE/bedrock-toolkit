package fleet

import (
	"cmp"
	"maps"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// Pick keeps part of the setups' usage: one product and one region called from; "" keeps all.
type Pick struct {
	Product    string `json:"product,omitempty"`
	CallRegion string `json:"call_region,omitempty"`
}

// take is the active users and spend of p that pick keeps; ok is false when it keeps none of p.
func (pick Pick) take(p usage.FleetProduct) (active int, usd float64, ok bool) {
	if pick.Product != "" && p.Product != pick.Product {
		return 0, 0, false
	}
	if pick.CallRegion == "" {
		return p.ActiveUsers, p.TrackedUSD, true
	}
	for _, r := range Regions(p) {
		if r.Key == pick.CallRegion {
			return r.ActiveUsers, r.TrackedUSD, true
		}
	}
	return 0, 0, false
}

// Regions is p's split by region called from; a usage file from a version that didn't split has
// all of it in usage.UnknownRegion.
func Regions(p usage.FleetProduct) []usage.FleetSlice {
	if p.Regions == nil && p.TrackedUSD > 0 {
		return []usage.FleetSlice{{Key: usage.UnknownRegion, ActiveUsers: p.ActiveUsers, TrackedUSD: p.TrackedUSD}}
	}
	return p.Regions
}

// UnknownModel is the model of usage from a version that didn't split by model.
const UnknownModel = "(unknown)"

// Models is p's split by model, like Regions.
func Models(p usage.FleetProduct) []usage.FleetSlice {
	if p.Models == nil && p.TrackedUSD > 0 {
		return []usage.FleetSlice{{Key: UnknownModel, ActiveUsers: p.ActiveUsers, TrackedUSD: p.TrackedUSD}}
	}
	return p.Models
}

// SliceUsage is one region's or model's month across setups. ActiveUsers counts a user once per
// setup they spent at least $0.01 in it.
type SliceUsage struct {
	Key         string  `json:"key"`
	Setups      int     `json:"setups"`
	ActiveUsers int     `json:"active_users"`
	TrackedUSD  float64 `json:"tracked_usd"`
}

// UsageByRegion sums the setups' month per region called from, most spend first; product keeps
// only that one.
func UsageByRegion(us map[string]*usage.FleetUsage, product string) []SliceUsage {
	return bySlice(us, product, Regions)
}

// UsageByModel sums the setups' month per model, most spend first; product keeps only that one.
// It can't keep one region: the files don't split models by region.
func UsageByModel(us map[string]*usage.FleetUsage, product string) []SliceUsage {
	return bySlice(us, product, Models)
}

func bySlice(us map[string]*usage.FleetUsage, product string, split func(usage.FleetProduct) []usage.FleetSlice) []SliceUsage {
	by := map[string]*SliceUsage{}
	for _, u := range us {
		seen := map[string]bool{}
		for _, p := range u.Products {
			if product != "" && p.Product != product {
				continue
			}
			for _, s := range split(p) {
				t := by[s.Key]
				if t == nil {
					t = &SliceUsage{Key: s.Key}
					by[s.Key] = t
				}
				if !seen[s.Key] {
					seen[s.Key] = true
					t.Setups++
				}
				t.ActiveUsers += s.ActiveUsers
				t.TrackedUSD += s.TrackedUSD
			}
		}
	}
	return sortSlices(by)
}

func sortSlices(by map[string]*SliceUsage) []SliceUsage {
	out := make([]SliceUsage, 0, len(by))
	for _, t := range by {
		t.TrackedUSD = cents(t.TrackedUSD)
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TrackedUSD != out[j].TrackedUSD {
			return out[i].TrackedUSD > out[j].TrackedUSD
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// Tracked is a setup's tracked spend in its usage file u that pick keeps; 0 without one.
func Tracked(u *usage.FleetUsage, pick Pick) float64 {
	if u == nil {
		return 0
	}
	t := 0.0
	for _, p := range u.Products {
		if _, usd, ok := pick.take(p); ok {
			t += usd
		}
	}
	return cents(t)
}

// Forecast is month's end-of-month spend from its days: the total for a past month; for the
// current one, the spend so far plus the average of the complete (not partial) days for each day
// left. Nil for a current month without a complete day, or a future month.
func Forecast(month string, days []DayUsage, now time.Time) *float64 {
	total, complete, n := 0.0, 0.0, 0
	for _, d := range days {
		total += d.TrackedUSD
		if !d.Partial {
			complete += d.TrackedUSD
			n++
		}
	}
	this := now.UTC().Format("2006-01")
	switch {
	case month < this:
		v := cents(total)
		return &v
	case month > this || n == 0:
		return nil
	}
	v := cents(max(total, complete+complete/float64(n)*float64(DaysIn(month)-n)))
	return &v
}

// DaysIn is the number of days of month (YYYY-MM); 0 if it isn't one.
func DaysIn(month string) int {
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return 0
	}
	return t.AddDate(0, 1, -1).Day()
}

// Elapsed is the share of month gone at now, 0 to 1.
func Elapsed(month string, now time.Time) float64 {
	start, err := time.Parse("2006-01", month)
	if err != nil {
		return 0
	}
	end := start.AddDate(0, 1, 0)
	switch now = now.UTC(); {
	case !now.After(start):
		return 0
	case !now.Before(end):
		return 1
	}
	return float64(now.Sub(start)) / float64(end.Sub(start))
}

// Cumulative is the running total of days' spend.
func Cumulative(days []DayUsage) []float64 {
	out := make([]float64, len(days))
	t := 0.0
	for i, d := range days {
		t += d.TrackedUSD
		out[i] = cents(t)
	}
	return out
}

// ToDay is the spend of days up to and including day of the month (1-based).
func ToDay(days []DayUsage, day int) float64 {
	t := 0.0
	for i, d := range days {
		if i >= day {
			break
		}
		t += d.TrackedUSD
	}
	return cents(t)
}

// PersonForecast is p's end-of-month budget spend at their pace when the report was sent; nil
// before the month's first day is over or when the report is of another month.
func PersonForecast(p Person, r Report) *float64 {
	if r.Month != r.ReportedAt.UTC().Format("2006-01") {
		return nil
	}
	f := Elapsed(r.Month, r.ReportedAt)
	if f*float64(DaysIn(r.Month)) < 1 {
		return nil
	}
	v := cents(p.SpendUSD / f)
	return &v
}

// StaleAfter is how long an installed setup may go without reporting; the Lambda reports daily.
const StaleAfter = 25 * time.Hour

// Stale reports whether an installed setup hasn't reported for more than StaleAfter.
func Stale(r Report, now time.Time) bool {
	return r.Status == StatusActive && now.Sub(r.ReportedAt) > StaleAfter
}

// Summary is the headline numbers of a set of setups in a month: the summary block of fleet report
// and the cards of the web app.
type Summary struct {
	Month string `json:"month"`
	// SpendUSD is the tracked spend from the setups' daily usage; ForecastUSD the end of month.
	SpendUSD       float64  `json:"spend_usd"`
	ForecastUSD    *float64 `json:"forecast_usd,omitempty"`
	ElapsedPercent float64  `json:"elapsed_percent"`
	// Compare is the month compared to; CompareToDateUSD its spend through the same day of the
	// month, CompareUSD the whole month, ChangePercent SpendUSD against CompareToDateUSD.
	Compare          string   `json:"compare,omitempty"`
	CompareToDateUSD *float64 `json:"compare_to_date_usd,omitempty"`
	CompareUSD       *float64 `json:"compare_usd,omitempty"`
	ChangePercent    *float64 `json:"change_percent,omitempty"`
	// ActiveUsers spent at least $0.01 this month; CompareActiveUsers in the whole compare month.
	ActiveUsers        int  `json:"active_users"`
	CompareActiveUsers *int `json:"compare_active_users,omitempty"`
	// ActiveOf is the users onboarded in the month's usage files, as fleet report --by month counts
	// them: unlike Onboarded, it includes setups since uninstalled or moved.
	ActiveOf int `json:"active_of"`
	// Onboarded, Paused and NearLimit count the installed setups' users now, from their reports.
	Onboarded int `json:"onboarded"`
	Paused    int `json:"paused"`
	NearLimit int `json:"near_limit"`
	// Setups is the installed setups; Stale those without a report for more than a day; NoUsage
	// those without a usage file for the month. Regions is the regions called from (known ones).
	Setups   int `json:"setups"`
	Stale    int `json:"stale"`
	NoUsage  int `json:"no_usage"`
	Accounts int `json:"accounts"`
	Regions  int `json:"regions"`
}

// SummarizeFleet sums up the installed setups of reports for month: cur is month's usage by Key, prev
// that of the compare month ("" for none).
func SummarizeFleet(reports []Report, cur, prev map[string]*usage.FleetUsage, month, compare string, pick Pick, now time.Time) Summary {
	s := Summary{Month: month, ElapsedPercent: float64(int(Elapsed(month, now)*1000+0.5)) / 10}
	accounts := map[string]bool{}
	for _, r := range reports {
		if r.Status != StatusActive {
			continue
		}
		c := r.Users
		if pick.Product != "" {
			c = Counts{}
			for _, p := range ReportProducts(r) {
				if p.Product == pick.Product {
					c = p.Users
				}
			}
		}
		s.Setups++
		accounts[r.Account] = true
		s.Onboarded += c.Onboarded
		s.Paused += c.Paused
		s.NearLimit += c.NearLimit
		if Stale(r, now) {
			s.Stale++
		}
		if u := cur[Key(r.Account, r.ID)]; u == nil || u.Month != month {
			s.NoUsage++
		}
	}
	s.Accounts = len(accounts)
	days := UsageByDay(cur, month, pick, now)
	// Each setup's month total, as the setups table and fleet report sum it: the files round
	// every day, so the days can add up a few cents apart.
	for _, u := range cur {
		if u != nil && u.Month == month {
			s.SpendUSD += Tracked(u, pick)
		}
	}
	s.SpendUSD = cents(s.SpendUSD)
	if s.NoUsage < s.Setups {
		s.ForecastUSD = Forecast(month, days, now)
	}
	for _, p := range UsageByProduct(cur, pick) {
		s.ActiveUsers += p.ActiveUsers
		s.ActiveOf += p.Onboarded
	}
	for _, r := range UsageByRegion(cur, pick.Product) {
		if r.Key != usage.UnknownRegion && r.TrackedUSD > 0 && (pick.CallRegion == "" || r.Key == pick.CallRegion) {
			s.Regions++
		}
	}
	if compare == "" {
		return s
	}
	s.Compare = compare
	total, toDate := compareTotals(prev, month, compare, pick, now)
	s.CompareUSD, s.CompareToDateUSD = &total, &toDate
	s.ChangePercent = usage.Change(s.SpendUSD, toDate)
	n := 0
	for _, p := range UsageByProduct(prev, pick) {
		n += p.ActiveUsers
	}
	s.CompareActiveUsers = &n
	return s
}

// SetupStats is one setup's line of the setups table: its usage this month and against compare.
type SetupStats struct {
	// TrackedUSD is the month's tracked spend; CompareUSD the compare month's through CompareDay.
	TrackedUSD    float64  `json:"tracked_usd"`
	ForecastUSD   *float64 `json:"forecast_usd,omitempty"`
	CompareUSD    *float64 `json:"compare_usd,omitempty"`
	ChangePercent *float64 `json:"change_percent,omitempty"`
	Stale         bool     `json:"stale"`
	// HasUsage is false without a usage file for the month.
	HasUsage bool `json:"has_usage"`
	// StoppedAt is when the setup's usage stopped (see StoppedExports): its spend after it is
	// unknown, so it has no forecast.
	StoppedAt string `json:"export_stopped_at,omitempty"`
	// StoppedCause is Stopped.Cause.
	StoppedCause string `json:"export_stopped_cause,omitempty"`
}

// StatsOf is r's SetupStats: cur and prev are its usage files of month and of the compare month
// (nil for none); compare is "" for no comparison.
func StatsOf(r Report, cur, prev *usage.FleetUsage, month, compare string, pick Pick, now time.Time) SetupStats {
	s := SetupStats{Stale: Stale(r, now), HasUsage: cur != nil && cur.Month == month}
	if s.HasUsage {
		s.TrackedUSD = Tracked(cur, pick)
		if st := StoppedExports([]Report{r}, map[string]*usage.FleetUsage{Key(r.Account, r.ID): cur}); len(st) > 0 {
			s.StoppedAt, s.StoppedCause = st[0].Since, st[0].Cause
		} else if r.Status == StatusActive {
			s.ForecastUSD = Forecast(month, UsageByDay(map[string]*usage.FleetUsage{"": cur}, month, pick, now), now)
		}
	}
	if compare != "" {
		_, v := compareTotals(map[string]*usage.FleetUsage{"": prev}, month, compare, pick, now)
		s.CompareUSD = &v
		s.ChangePercent = usage.Change(s.TrackedUSD, v)
	}
	return s
}

// CompareDay is the last day of the month that month's spend is compared through: today for the
// current month; 31 (every day) for a past one.
func CompareDay(month string, now time.Time) int {
	if month < now.UTC().Format("2006-01") {
		return 31
	}
	return now.UTC().Day()
}

// compareTotals is the compare month's whole spend and its spend through CompareDay of month.
func compareTotals(prev map[string]*usage.FleetUsage, month, compare string, pick Pick, now time.Time) (total, toDate float64) {
	start, _ := time.Parse("2006-01", compare)
	pd := UsageByDay(prev, compare, pick, start.AddDate(0, 2, 0))
	return cents(ToDay(pd, len(pd))), ToDay(pd, CompareDay(month, now))
}

// Through cuts the usage files of us to the days up to day of the month, to compare a month so far
// with the same days of another: the products' spend, and their regions' and models', are summed
// from those days. Active users stay the whole month's: daily usage can't count them for a span.
func Through(us map[string]*usage.FleetUsage, day int) map[string]*usage.FleetUsage {
	out := make(map[string]*usage.FleetUsage, len(us))
	for k, u := range us {
		if u == nil {
			continue
		}
		type sum struct {
			usd             float64
			regions, models map[string]float64
		}
		sums := map[string]*sum{}
		c := *u
		c.Days = nil
		for _, d := range u.Days {
			if n, err := strconv.Atoi(d.Date[len(d.Date)-2:]); err != nil || n > day {
				continue
			}
			c.Days = append(c.Days, d)
			for _, p := range d.Products {
				s := sums[p.Product]
				if s == nil {
					s = &sum{regions: map[string]float64{}, models: map[string]float64{}}
					sums[p.Product] = s
				}
				s.usd += p.TrackedUSD
				for _, r := range p.Regions {
					s.regions[r.Key] += r.TrackedUSD
				}
				for _, m := range p.Models {
					s.models[m.Key] += m.TrackedUSD
				}
			}
		}
		cut := func(slices []usage.FleetSlice, by map[string]float64) []usage.FleetSlice {
			var out []usage.FleetSlice
			for _, sl := range slices {
				if v := cents(by[sl.Key]); v > 0 {
					out = append(out, usage.FleetSlice{Key: sl.Key, ActiveUsers: sl.ActiveUsers, TrackedUSD: v})
				}
			}
			return out
		}
		c.Products = make([]usage.FleetProduct, len(u.Products))
		for i, p := range u.Products {
			s := sums[p.Product]
			if s == nil {
				s = &sum{}
			}
			p.TrackedUSD = cents(s.usd)
			if p.Regions != nil {
				p.Regions = cut(p.Regions, s.regions)
			}
			if p.Models != nil {
				p.Models = cut(p.Models, s.models)
			}
			c.Products[i] = p
		}
		out[k] = &c
	}
	return out
}

// Rank is one model's place in a period: 1 is the most spend; 0 means no spend.
type Rank struct {
	Rank         int     `json:"rank"`
	TrackedUSD   float64 `json:"tracked_usd"`
	SharePercent float64 `json:"share_percent"`
	ActiveUsers  int     `json:"active_users"`
}

// ModelRank is one model over the periods of a ranking, in their order.
type ModelRank struct {
	Model   string `json:"model"`
	Periods []Rank `json:"periods"`
	// Change is how many places the model moved up in the last period against the one before (down
	// is negative); nil when it had no spend in either.
	Change *int `json:"change,omitempty"`
}

// Ranking is the models' ranks over periods (months or days), by the last period's rank, then by
// total spend.
type Ranking struct {
	Periods []string    `json:"periods"`
	Models  []ModelRank `json:"models"`
}

// RankModels ranks the models in each month of byMonth (month to usage by Key), months oldest
// first; product keeps only that one.
func RankModels(byMonth map[string]map[string]*usage.FleetUsage, months []string, product string) Ranking {
	periods := make([][]SliceUsage, len(months))
	for i, m := range months {
		periods[i] = UsageByModel(byMonth[m], product)
	}
	return rank(months, periods)
}

// RankModelsByDay ranks the models in each day of month through now.
func RankModelsByDay(us map[string]*usage.FleetUsage, month, product string, now time.Time) Ranking {
	dates := usage.Dates(month, now)
	by := make([]map[string]*SliceUsage, len(dates))
	index := map[string]int{}
	for i, d := range dates {
		index[d] = i
		by[i] = map[string]*SliceUsage{}
	}
	for _, u := range us {
		for _, d := range u.Days {
			i, ok := index[d.Date]
			if !ok {
				continue
			}
			for _, p := range d.Products {
				if product != "" && p.Product != product {
					continue
				}
				for _, s := range Models(p) {
					t := by[i][s.Key]
					if t == nil {
						t = &SliceUsage{Key: s.Key}
						by[i][s.Key] = t
					}
					t.ActiveUsers += s.ActiveUsers
					t.TrackedUSD += s.TrackedUSD
				}
			}
		}
	}
	periods := make([][]SliceUsage, len(dates))
	for i := range dates {
		periods[i] = sortSlices(by[i])
	}
	return rank(dates, periods)
}

// rank builds the ranking from each period's models, most spend first.
func rank(labels []string, periods [][]SliceUsage) Ranking {
	models := map[string]*ModelRank{}
	total := map[string]float64{}
	for i, ps := range periods {
		sum := 0.0
		for _, s := range ps {
			sum += s.TrackedUSD
		}
		n := 0
		for _, s := range ps {
			if s.TrackedUSD <= 0 {
				continue
			}
			n++
			m := models[s.Key]
			if m == nil {
				m = &ModelRank{Model: s.Key, Periods: make([]Rank, len(periods))}
				models[s.Key] = m
			}
			m.Periods[i] = Rank{Rank: n, TrackedUSD: s.TrackedUSD, ActiveUsers: s.ActiveUsers,
				SharePercent: float64(int(s.TrackedUSD/sum*1000+0.5)) / 10}
			total[s.Key] += s.TrackedUSD
		}
	}
	out := Ranking{Periods: slices.Clone(labels), Models: []ModelRank{}}
	if out.Periods == nil {
		out.Periods = []string{}
	}
	for _, k := range slices.Sorted(maps.Keys(models)) {
		m := *models[k]
		if n := len(m.Periods); n >= 2 && (m.Periods[n-1].Rank > 0 || m.Periods[n-2].Rank > 0) {
			c := rankChange(m.Periods[n-2].Rank, m.Periods[n-1].Rank, len(models))
			m.Change = &c
		}
		out.Models = append(out.Models, m)
	}
	last := len(labels) - 1
	sort.SliceStable(out.Models, func(i, j int) bool {
		a, b := out.Models[i], out.Models[j]
		if last >= 0 {
			ra, rb := a.Periods[last].Rank, b.Periods[last].Rank
			if (ra == 0) != (rb == 0) {
				return ra != 0
			}
			if ra != rb {
				return ra < rb
			}
		}
		return cmp.Compare(total[b.Model], total[a.Model]) < 0
	})
	return out
}

// rankChange is how many places a model moved up from rank was to rank now; a model without spend
// in a period counts as one below the last.
func rankChange(was, now, models int) int {
	if was == 0 {
		was = models + 1
	}
	if now == 0 {
		now = models + 1
	}
	return was - now
}
