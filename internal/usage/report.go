package usage

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/SUSE/bedrock-toolkit/internal/pause"
)

// User is someone with a budget in a month: tracked spend is spend through their personal role
// (Role; any role when empty) whose owner tag is their email.
type User struct {
	Email      string
	Role       string
	Product    string
	LimitUSD   float64
	TriggerUSD float64
	Pause      pause.Status
	PauseKnown bool
}

// UserRow is one line of the users table.
type UserRow struct {
	Email       string   `json:"email"`
	Product     string   `json:"product,omitempty"`
	LimitUSD    float64  `json:"limit_usd"`
	TriggerUSD  float64  `json:"trigger_usd"`
	SpentUSD    float64  `json:"spent_usd"`
	UsedPercent float64  `json:"used_percent"`
	ForecastUSD *float64 `json:"forecast_usd"`
	Pause       string   `json:"pause"`
	PauseText   string   `json:"pause_text"`
	// Regions and Models split SpentUSD by the region the user called from and by model, the most
	// first.
	Regions []Amount `json:"regions,omitempty"`
	Models  []Amount `json:"models,omitempty"`
}

// Caller is one untracked caller.
type Caller struct {
	Who      string  `json:"who"`
	UsedVia  string  `json:"used_via"`
	USD      float64 `json:"usd"`
	LastUsed string  `json:"last_used"`
}

// MonthReport is usage for one month.
type MonthReport struct {
	Month   string `json:"month"`
	Current bool   `json:"current"`
	// Through is the last day of the current month's data; of a compare month cut to the same day
	// (CutTo), that day.
	Through  string       `json:"through,omitempty"`
	Note     string       `json:"note,omitempty"`
	Files    int          `json:"files"`
	Users    []UserRow    `json:"users"`
	Products []ProductRow `json:"products"`
	// Regions and Models sum the users' tracked spend per region called from and per model.
	Regions    []KeyRow `json:"regions"`
	Models     []KeyRow `json:"models"`
	TrackedUSD float64  `json:"tracked_usd"`
	// ActiveUsers is the number of users who spent at least MinUSD.
	ActiveUsers int `json:"active_users"`
	// ProductFilter is --product: only these products' users, and no untracked spend.
	ProductFilter []string `json:"product_filter,omitempty"`
	Untracked     []Caller `json:"untracked"`
	UntrackedUSD  float64  `json:"untracked_usd"`
	// OtherIDsUSD is spend through personal roles of other ids (other setups in the account).
	OtherIDsUSD float64 `json:"other_ids_usd"`
}

// MinUSD is the smallest caller total shown; smaller callers are left out of the list (not the total).
const MinUSD = 0.01

// Classify names a caller and how they called: the session name (an SSO user's email) or IAM user
// name, and "SSO role X", "personal role without owner tag: R", "role R" or "IAM user".
func Classify(arn, owner string) (who, via string) {
	parts := strings.Split(arn, "/")
	who = parts[len(parts)-1]
	switch {
	case strings.Contains(arn, ":assumed-role/") && len(parts) >= 3:
		role := parts[1]
		switch {
		case strings.HasPrefix(role, "AWSReservedSSO_"):
			ps := strings.TrimPrefix(role, "AWSReservedSSO_")
			if i := strings.LastIndex(ps, "_"); i > 0 {
				ps = ps[:i]
			}
			via = "SSO role " + ps
		case strings.HasPrefix(role, "bedrock-user-") && owner == "":
			via = "personal role without owner tag: " + role
		case strings.HasPrefix(role, "bedrock-user-"):
			via = "personal role without budget: " + role
		default:
			via = "role " + role
		}
	case strings.Contains(arn, ":user/"):
		via = "IAM user"
	default:
		via = arn
	}
	return who, via
}

type userSet map[string]User

func newUserSet(users []User) userSet {
	s := userSet{}
	for _, u := range users {
		s[strings.ToLower(u.Email)] = u
	}
	return s
}

func (s userSet) owner(l Line) (User, bool) {
	if l.Owner == "" {
		return User{}, false
	}
	u, ok := s[strings.ToLower(l.Owner)]
	// The user's IAM user is tagged owner too, so its spend counts in the user's budget.
	if ok && u.Role != "" && principalRole(l.Principal) != u.Role && !strings.Contains(l.Principal, ":user/") {
		return User{}, false
	}
	return u, ok
}

// principalRole is the role name of an assumed-role ARN, else "".
func principalRole(arn string) string {
	parts := strings.Split(arn, "/")
	if strings.Contains(arn, ":assumed-role/") && len(parts) >= 3 {
		return parts[1]
	}
	return ""
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// MonthStart parses YYYY-MM.
func MonthStart(month string) (time.Time, error) {
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return t, fmt.Errorf("month must be YYYY-MM (got %q)", month)
	}
	return t.UTC(), nil
}

// Summarize builds a month's report for the setup id. For the current month (now inside the month)
// it adds a forecast; otherwise pause state is as of the end of the month. Spend through personal
// roles of other ids is summed apart: it belongs to another setup's report.
func Summarize(month, id string, lines []Line, users []User, now time.Time) MonthReport {
	start, _ := MonthStart(month)
	end := pause.NextMonth(start)
	current := !now.Before(start) && now.Before(end)
	set := newUserSet(users)
	r := MonthReport{Month: month, Current: current, Users: []UserRow{}, Products: []ProductRow{}, Untracked: []Caller{}}
	if current {
		r.Through = now.UTC().Format("2006-01-02")
	}
	spent := map[string]float64{}
	regions, models := map[string]map[string]float64{}, map[string]map[string]float64{}
	type key struct{ who, via string }
	callers := map[key]*Caller{}
	last := map[key]time.Time{}
	for _, l := range lines {
		u, kind := set.classify(l, id)
		switch kind {
		case kindTracked:
			k := strings.ToLower(u.Email)
			spent[k] += l.Cost
			addTo(regions, k, RegionOf(l), l.Cost)
			addTo(models, k, ModelOf(l), l.Cost)
			r.TrackedUSD += l.Cost
			continue
		case kindOtherID:
			r.OtherIDsUSD += l.Cost
			continue
		}
		who, via := Classify(l.Principal, l.Owner)
		k := key{who, via}
		c := callers[k]
		if c == nil {
			c = &Caller{Who: who, UsedVia: via}
			callers[k] = c
		}
		c.USD += l.Cost
		r.UntrackedUSD += l.Cost
		if l.Start.After(last[k]) {
			last[k] = l.Start
		}
	}
	stateTime := now
	if !current {
		stateTime = start
	}
	for _, u := range users {
		s := spent[strings.ToLower(u.Email)]
		row := UserRow{Email: u.Email, Product: u.Product, LimitUSD: u.LimitUSD, TriggerUSD: u.TriggerUSD, SpentUSD: round2(s),
			Regions: amounts(regions[strings.ToLower(u.Email)]), Models: amounts(models[strings.ToLower(u.Email)])}
		if u.LimitUSD > 0 {
			row.UsedPercent = math.Round(s / u.LimitUSD * 100)
		}
		if u.PauseKnown {
			row.Pause, row.PauseText = string(u.Pause.State), u.Pause.Text(stateTime)
		} else {
			row.Pause, row.PauseText = "unknown", "unknown"
		}
		if current && u.Pause.State != pause.Paused && u.Pause.State != pause.Off {
			days := float64(end.Sub(start).Hours() / 24)
			f := math.Round(s / float64(now.UTC().Day()) * days)
			row.ForecastUSD = &f
		}
		r.Users = append(r.Users, row)
	}
	sort.Slice(r.Users, func(i, j int) bool { return r.Users[i].Email < r.Users[j].Email })
	r.Products = byProduct(r.Users)
	r.Regions, r.Models = byKey(r.Users, func(u UserRow) []Amount { return u.Regions }), byKey(r.Users, func(u UserRow) []Amount { return u.Models })
	r.ActiveUsers = activeUsers(r.Users)
	for k, c := range callers {
		c.USD = round2(c.USD)
		if c.USD < MinUSD {
			continue
		}
		if t := last[k]; !t.IsZero() {
			c.LastUsed = t.Format("2006-01-02")
		}
		r.Untracked = append(r.Untracked, *c)
	}
	sortCallers(r.Untracked)
	r.TrackedUSD, r.UntrackedUSD, r.OtherIDsUSD = round2(r.TrackedUSD), round2(r.UntrackedUSD), round2(r.OtherIDsUSD)
	return r
}

func sortCallers(c []Caller) {
	sort.Slice(c, func(i, j int) bool {
		if c[i].USD != c[j].USD {
			return c[i].USD > c[j].USD
		}
		if c[i].Who != c[j].Who {
			return c[i].Who < c[j].Who
		}
		return c[i].UsedVia < c[j].UsedVia
	})
}

// HasUntracked reports whether there is untracked spend worth following up (exit 2).
func (r MonthReport) HasUntracked() bool { return len(r.Untracked) > 0 }

func dollars(v float64) string {
	if v == math.Trunc(v) {
		return "$" + strconv.FormatInt(int64(v), 10)
	}
	return "$" + strconv.FormatFloat(v, 'f', 2, 64)
}

func cents(v float64) string { return "$" + strconv.FormatFloat(v, 'f', 2, 64) }

// NoProduct names users whose product is unknown (a past month's snapshot without it).
const NoProduct = "(none)"

// ProductRow is one line of the products table: the users with that product tag, summed.
type ProductRow struct {
	Product     string   `json:"product"`
	Users       int      `json:"users"`
	ActiveUsers int      `json:"active_users"`
	LimitUSD    float64  `json:"limit_usd"`
	SpentUSD    float64  `json:"spent_usd"`
	UsedPercent float64  `json:"used_percent"`
	ForecastUSD *float64 `json:"forecast_usd"`
}

func productOf(u UserRow) string {
	if u.Product == "" {
		return NoProduct
	}
	return u.Product
}

// byProduct sums the users per product. The forecast sums the users that have one.
func byProduct(users []UserRow) []ProductRow {
	idx := map[string]int{}
	out := []ProductRow{}
	for _, u := range users {
		p := productOf(u)
		i, ok := idx[p]
		if !ok {
			i = len(out)
			idx[p] = i
			out = append(out, ProductRow{Product: p})
		}
		r := &out[i]
		r.Users++
		if u.Active() {
			r.ActiveUsers++
		}
		r.LimitUSD += u.LimitUSD
		r.SpentUSD = round2(r.SpentUSD + u.SpentUSD)
		if u.ForecastUSD != nil {
			f := *u.ForecastUSD
			if r.ForecastUSD != nil {
				f += *r.ForecastUSD
			}
			r.ForecastUSD = &f
		}
	}
	for i := range out {
		if out[i].LimitUSD > 0 {
			out[i].UsedPercent = math.Round(out[i].SpentUSD / out[i].LimitUSD * 100)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Product < out[j].Product })
	return out
}

// Sections selects what Write prints: tracked spend (per user, or per product with ByProduct, or per
// region or model with By) and untracked spend. Compare adds another month's spend and the change to
// the product, region and model tables; CompareDays adds its cumulative spend to the day table.
type Sections struct {
	Tracked, Untracked, ByProduct bool
	By                            string
	Compare                       *MonthReport
	CompareDays                   *DayReport
}

// keyed is the table of a breakdown by product, region or model, with the compare month's rows.
func (s Sections) keyed(r MonthReport) (title string, rows, cmp []KeyRow, ok bool) {
	pick := func(m MonthReport) []KeyRow {
		switch s.By {
		case "region":
			return m.Regions
		case "model":
			return m.Models
		}
		out := []KeyRow{}
		for _, p := range m.Products {
			out = append(out, KeyRow{Key: p.Product, ActiveUsers: p.ActiveUsers, SpentUSD: p.SpentUSD})
		}
		return out
	}
	switch {
	case s.By == "region":
		title = "CALLED FROM REGION"
	case s.By == "model":
		title = "MODELS"
	case s.ByProduct && s.Compare != nil:
		title = "PRODUCTS"
	default:
		return "", nil, nil, false
	}
	if s.Compare != nil {
		cmp = pick(*s.Compare)
	}
	return title, pick(r), cmp, true
}

// Write prints the report as text.
func (r MonthReport) Write(w io.Writer, s Sections) {
	if r.Current {
		through, _ := time.Parse("2006-01-02", r.Through)
		fmt.Fprintf(w, "%s (to %s, billing lags up to ~16 h)\n", r.Month, through.Format("Jan 2"))
	} else {
		fmt.Fprintf(w, "%s (%s)\n", r.Month, firstNonEmpty(r.Note, "final"))
	}
	if len(r.ProductFilter) > 0 {
		fmt.Fprintf(w, "Product %s\n", strings.Join(r.ProductFilter, ", "))
	}
	title, rows, cmpRows, keyed := s.keyed(r)
	switch {
	case s.Tracked && keyed:
		fmt.Fprintln(w)
		r.writeKeys(w, title, rows, s.Compare, cmpRows)
		fmt.Fprintln(w, "ACTIVE: users who spent at least $0.01 there this month.")
		if s.Compare != nil && s.Compare.Label() != s.Compare.Month {
			fmt.Fprintf(w, "%s: the same days of %s, to compare with this month so far.\n", s.Compare.Label(), s.Compare.Month)
		}
		if s.By == "region" {
			fmt.Fprintln(w, "Called from region: where the user's tools sent the call (billing). With cross-region inference the model may run in another region; only CloudTrail shows where.")
		}
	case s.Tracked && s.ByProduct:
		fmt.Fprintln(w)
		r.writeProducts(w)
	}
	if s.Tracked && !s.ByProduct && !keyed {
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		if r.Current {
			fmt.Fprintln(tw, "USERS\tLIMIT\tSPENT\tUSED\tFORECAST\tPAUSE")
		} else {
			fmt.Fprintln(tw, "USERS\tLIMIT\tSPENT\tUSED\tPAUSE")
		}
		for _, u := range r.Users {
			used := fmt.Sprintf("%.0f%%", u.UsedPercent)
			if r.Current {
				fc := "-"
				if u.ForecastUSD != nil {
					fc = dollars(*u.ForecastUSD)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", u.Email, dollars(u.LimitUSD), cents(u.SpentUSD), used, fc, u.PauseText)
			} else {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", u.Email, dollars(u.LimitUSD), cents(u.SpentUSD), used, u.PauseText)
			}
		}
		if len(r.Users) == 0 {
			fmt.Fprintln(tw, "(no users)")
		}
		fmt.Fprintf(tw, "Tracked total\t\t%s\n", cents(r.TrackedUSD))
		_ = tw.Flush()
		if len(r.Users) > 0 {
			fmt.Fprintf(w, "%d of %d users active (spent at least $0.01)\n", r.ActiveUsers, len(r.Users))
		}
	}
	if s.Tracked {
		if r.OtherIDsUSD >= MinUSD {
			fmt.Fprintf(w, "Other setups in this account (personal roles of other ids): %s\n", cents(r.OtherIDsUSD))
		}
	}
	if len(r.ProductFilter) > 0 {
		fmt.Fprintln(w, "\nUntracked spend has no product; run without --product to see it.")
		return
	}
	if s.Untracked {
		fmt.Fprintln(w)
		if !r.HasUntracked() {
			fmt.Fprintln(w, "Everyone used their personal role. Nothing to follow up.")
			return
		}
		fmt.Fprintln(w, "UNTRACKED (outside personal roles)")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "WHO\tUSED VIA\tUSD\tLAST USED")
		for _, c := range r.Untracked {
			fmt.Fprintf(tw, "%s\t%s\t%.2f\t%s\n", c.Who, c.UsedVia, c.USD, c.LastUsed)
		}
		fmt.Fprintf(tw, "Untracked total\t\t%s\t\n", cents(r.UntrackedUSD))
		_ = tw.Flush()
	}
}

func (r MonthReport) writeProducts(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if r.Current {
		fmt.Fprintln(tw, "PRODUCTS\tACTIVE\tLIMIT\tSPENT\tUSED\tFORECAST")
	} else {
		fmt.Fprintln(tw, "PRODUCTS\tACTIVE\tLIMIT\tSPENT\tUSED")
	}
	for _, p := range r.Products {
		used := fmt.Sprintf("%.0f%%", p.UsedPercent)
		if r.Current {
			fc := "-"
			if p.ForecastUSD != nil {
				fc = dollars(*p.ForecastUSD)
			}
			fmt.Fprintf(tw, "%s\t%d/%d\t%s\t%s\t%s\t%s\n", p.Product, p.ActiveUsers, p.Users, dollars(p.LimitUSD), cents(p.SpentUSD), used, fc)
		} else {
			fmt.Fprintf(tw, "%s\t%d/%d\t%s\t%s\t%s\n", p.Product, p.ActiveUsers, p.Users, dollars(p.LimitUSD), cents(p.SpentUSD), used)
		}
	}
	if len(r.Products) == 0 {
		fmt.Fprintln(tw, "(no users)")
	}
	fmt.Fprintf(tw, "Tracked total\t%d/%d\t\t%s\n", r.ActiveUsers, len(r.Users), cents(r.TrackedUSD))
	_ = tw.Flush()
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// Series is one row of the multi-month table.
type Series struct {
	Who      string             `json:"who"`
	UsedVia  string             `json:"used_via,omitempty"`
	ByMonth  map[string]float64 `json:"by_month"`
	TotalUSD float64            `json:"total_usd"`
	// ActiveByMonth is a product's active users per month.
	ActiveByMonth map[string]int `json:"active_by_month,omitempty"`
}

// MultiReport is usage over several months: one row per user and per untracked caller.
type MultiReport struct {
	Months         []string           `json:"months"`
	Users          []Series           `json:"users"`
	Products       []Series           `json:"products"`
	Regions        []Series           `json:"regions"`
	Models         []Series           `json:"models"`
	Untracked      []Series           `json:"untracked"`
	TrackedTotals  map[string]float64 `json:"tracked_totals"`
	UntrackedTotal map[string]float64 `json:"untracked_totals"`
	ProductFilter  []string           `json:"product_filter,omitempty"`
}

// Combine builds the multi-month table from monthly reports (oldest first).
func Combine(reports []MonthReport) MultiReport {
	m := MultiReport{Users: []Series{}, Products: []Series{}, Regions: []Series{}, Models: []Series{}, Untracked: []Series{}, TrackedTotals: map[string]float64{}, UntrackedTotal: map[string]float64{}}
	users, products := map[string]*Series{}, map[string]*Series{}
	regions, models := map[string]*Series{}, map[string]*Series{}
	callers := map[[2]string]*Series{}
	keyed := func(to map[string]*Series, month string, rows []KeyRow) {
		for _, k := range rows {
			s := to[k.Key]
			if s == nil {
				s = &Series{Who: k.Key, ByMonth: map[string]float64{}, ActiveByMonth: map[string]int{}}
				to[k.Key] = s
			}
			s.ByMonth[month] = k.SpentUSD
			s.ActiveByMonth[month] = k.ActiveUsers
			s.TotalUSD = round2(s.TotalUSD + k.SpentUSD)
		}
	}
	for _, r := range reports {
		keyed(regions, r.Month, r.Regions)
		keyed(models, r.Month, r.Models)
		m.Months = append(m.Months, r.Month)
		m.ProductFilter = r.ProductFilter
		m.TrackedTotals[r.Month] = r.TrackedUSD
		m.UntrackedTotal[r.Month] = r.UntrackedUSD
		for _, u := range r.Users {
			s := users[u.Email]
			if s == nil {
				s = &Series{Who: u.Email, ByMonth: map[string]float64{}}
				users[u.Email] = s
			}
			s.ByMonth[r.Month] = u.SpentUSD
			s.TotalUSD = round2(s.TotalUSD + u.SpentUSD)
			p := productOf(u)
			ps := products[p]
			if ps == nil {
				ps = &Series{Who: p, ByMonth: map[string]float64{}, ActiveByMonth: map[string]int{}}
				products[p] = ps
			}
			ps.ByMonth[r.Month] = round2(ps.ByMonth[r.Month] + u.SpentUSD)
			ps.TotalUSD = round2(ps.TotalUSD + u.SpentUSD)
			if u.Active() {
				ps.ActiveByMonth[r.Month]++
			}
		}
		for _, c := range r.Untracked {
			k := [2]string{c.Who, c.UsedVia}
			s := callers[k]
			if s == nil {
				s = &Series{Who: c.Who, UsedVia: c.UsedVia, ByMonth: map[string]float64{}}
				callers[k] = s
			}
			s.ByMonth[r.Month] = c.USD
			s.TotalUSD = round2(s.TotalUSD + c.USD)
		}
	}
	for _, s := range users {
		m.Users = append(m.Users, *s)
	}
	for _, s := range products {
		m.Products = append(m.Products, *s)
	}
	for _, s := range callers {
		m.Untracked = append(m.Untracked, *s)
	}
	for _, s := range regions {
		m.Regions = append(m.Regions, *s)
	}
	for _, s := range models {
		m.Models = append(m.Models, *s)
	}
	byTotal := func(ss []Series) {
		sort.Slice(ss, func(i, j int) bool {
			if ss[i].TotalUSD != ss[j].TotalUSD {
				return ss[i].TotalUSD > ss[j].TotalUSD
			}
			return ss[i].Who < ss[j].Who
		})
	}
	byTotal(m.Regions)
	byTotal(m.Models)
	sort.Slice(m.Products, func(i, j int) bool { return m.Products[i].Who < m.Products[j].Who })
	sort.Slice(m.Users, func(i, j int) bool { return m.Users[i].Who < m.Users[j].Who })
	sort.Slice(m.Untracked, func(i, j int) bool {
		a, b := m.Untracked[i], m.Untracked[j]
		if a.TotalUSD != b.TotalUSD {
			return a.TotalUSD > b.TotalUSD
		}
		return a.Who+a.UsedVia < b.Who+b.UsedVia
	})
	return m
}

// HasUntracked reports untracked spend in any month.
func (m MultiReport) HasUntracked() bool { return len(m.Untracked) > 0 }

func seriesName(r Series) string {
	if r.UsedVia != "" {
		return r.Who + " (" + r.UsedVia + ")"
	}
	return r.Who
}

// Write prints the multi-month table.
func (m MultiReport) Write(w io.Writer, s Sections) {
	section := func(title string, rows []Series, totals map[string]float64, totalLabel string) {
		// Names left-aligned, numbers right-aligned.
		table := [][]string{append(append([]string{title}, m.Months...), "TOTAL")}
		for _, r := range rows {
			row := []string{seriesName(r)}
			for _, mo := range m.Months {
				if v, ok := r.ByMonth[mo]; ok && r.ActiveByMonth != nil {
					row = append(row, fmt.Sprintf("%.2f (%d)", v, r.ActiveByMonth[mo]))
				} else if ok {
					row = append(row, fmt.Sprintf("%.2f", v))
				} else {
					row = append(row, "-")
				}
			}
			table = append(table, append(row, fmt.Sprintf("%.2f", r.TotalUSD)))
		}
		total := []string{totalLabel}
		sum := 0.0
		for _, mo := range m.Months {
			total = append(total, fmt.Sprintf("%.2f", totals[mo]))
			sum += totals[mo]
		}
		table = append(table, append(total, fmt.Sprintf("%.2f", round2(sum))))
		widths := make([]int, len(table[0]))
		for _, row := range table {
			for i, c := range row {
				widths[i] = max(widths[i], utf8.RuneCountInString(c))
			}
		}
		for _, row := range table {
			var b strings.Builder
			for i, c := range row {
				gap := strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c))
				if i == 0 {
					b.WriteString(c + gap)
				} else {
					b.WriteString("  " + gap + c)
				}
			}
			fmt.Fprintln(w, b.String())
		}
	}
	if len(m.ProductFilter) > 0 {
		fmt.Fprintf(w, "Product %s\n", strings.Join(m.ProductFilter, ", "))
	}
	switch {
	case s.Tracked && s.By == "region":
		section("CALLED FROM REGION", m.Regions, m.TrackedTotals, "Tracked total")
		fmt.Fprintln(w, "(n): users who spent at least $0.01 there that month")
	case s.Tracked && s.By == "model":
		section("MODELS", m.Models, m.TrackedTotals, "Tracked total")
		fmt.Fprintln(w, "(n): users who spent at least $0.01 on it that month")
	case s.Tracked && s.ByProduct:
		section("PRODUCTS", m.Products, m.TrackedTotals, "Tracked total")
		fmt.Fprintln(w, "(n): users who spent at least $0.01 that month")
	case s.Tracked:
		section("USERS", m.Users, m.TrackedTotals, "Tracked total")
	}
	if len(m.ProductFilter) > 0 {
		fmt.Fprintln(w, "\nUntracked spend has no product; run without --product to see it.")
		return
	}
	if s.Untracked {
		if s.Tracked {
			fmt.Fprintln(w)
		}
		if !m.HasUntracked() {
			fmt.Fprintln(w, "Everyone used their personal role. Nothing to follow up.")
			return
		}
		section("UNTRACKED", m.Untracked, m.UntrackedTotal, "Untracked total")
	}
}

// Amount is one row of a breakdown.
type Amount struct {
	Key string  `json:"key"`
	USD float64 `json:"usd"`
}

// Detail is one person's month: their spend per day, per model and per way of calling.
type Detail struct {
	Month    string   `json:"month"`
	Email    string   `json:"email"`
	User     *UserRow `json:"user,omitempty"`
	TotalUSD float64  `json:"total_usd"`
	Days     []Amount `json:"days"`
	Models   []Amount `json:"models"`
	Callers  []Caller `json:"callers"`
}

// Person builds the detail for one email: rows with that owner tag and rows whose caller session is
// that email (for example an SSO user calling outside the personal role).
func Person(rep MonthReport, lines []Line, email string) Detail {
	d := Detail{Month: rep.Month, Email: email, Days: []Amount{}, Models: []Amount{}, Callers: []Caller{}}
	for i := range rep.Users {
		if strings.EqualFold(rep.Users[i].Email, email) {
			u := rep.Users[i]
			d.User = &u
		}
	}
	days, models := map[string]float64{}, map[string]float64{}
	type key struct{ who, via string }
	callers := map[key]*Caller{}
	for _, l := range lines {
		who, via := Classify(l.Principal, l.Owner)
		if !strings.EqualFold(l.Owner, email) && !strings.EqualFold(who, email) {
			continue
		}
		if strings.EqualFold(l.Owner, email) && d.User != nil {
			via = "personal role"
		}
		d.TotalUSD += l.Cost
		days[l.Start.UTC().Format("2006-01-02")] += l.Cost
		model := l.Model
		if model == "" {
			model = "(unknown)"
		}
		models[model] += l.Cost
		k := key{who, via}
		c := callers[k]
		if c == nil {
			c = &Caller{Who: who, UsedVia: via}
			callers[k] = c
		}
		c.USD += l.Cost
		if day := l.Start.UTC().Format("2006-01-02"); day > c.LastUsed {
			c.LastUsed = day
		}
	}
	d.TotalUSD = round2(d.TotalUSD)
	for k, v := range days {
		d.Days = append(d.Days, Amount{k, round2(v)})
	}
	sort.Slice(d.Days, func(i, j int) bool { return d.Days[i].Key < d.Days[j].Key })
	for k, v := range models {
		d.Models = append(d.Models, Amount{k, round2(v)})
	}
	sort.Slice(d.Models, func(i, j int) bool {
		if d.Models[i].USD != d.Models[j].USD {
			return d.Models[i].USD > d.Models[j].USD
		}
		return d.Models[i].Key < d.Models[j].Key
	})
	for _, c := range callers {
		c.USD = round2(c.USD)
		d.Callers = append(d.Callers, *c)
	}
	sortCallers(d.Callers)
	return d
}

// Write prints the detail.
func (d Detail) Write(w io.Writer) {
	fmt.Fprintf(w, "%s  %s\n", d.Email, d.Month)
	if d.User != nil {
		fmt.Fprintf(w, "Limit %s, spent %s (%.0f%%), %s\n", dollars(d.User.LimitUSD), cents(d.User.SpentUSD), d.User.UsedPercent, d.User.PauseText)
	} else {
		fmt.Fprintln(w, "Not a user with a budget: all of this is untracked.")
	}
	if d.TotalUSD == 0 && len(d.Days) == 0 {
		fmt.Fprintln(w, "\nNo spend this month.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "\nDAY\tUSD")
	for _, a := range d.Days {
		fmt.Fprintf(tw, "%s\t%.2f\n", a.Key, a.USD)
	}
	fmt.Fprintln(tw, "\nMODEL\tUSD")
	for _, a := range d.Models {
		fmt.Fprintf(tw, "%s\t%.2f\n", a.Key, a.USD)
	}
	fmt.Fprintln(tw, "\nUSED VIA\tUSD")
	for _, c := range d.Callers {
		fmt.Fprintf(tw, "%s\t%.2f\n", c.UsedVia, c.USD)
	}
	fmt.Fprintf(tw, "\nTotal\t%s\n", cents(d.TotalUSD))
	_ = tw.Flush()
}

// UsersFromSnapshot returns a past month's users, limits and pause state from its snapshot.
func UsersFromSnapshot(s *pause.Snapshot) []User {
	out := make([]User, 0, len(s.Users))
	for _, u := range s.Users {
		out = append(out, User{
			Email: u.Email, Role: u.Role, Product: u.Product, LimitUSD: u.LimitUSD, TriggerUSD: u.TriggerUSD, PauseKnown: true,
			Pause: pause.Status{State: u.State, PausedAt: u.PausedAt, By: u.By, Reason: u.Reason},
		})
	}
	return out
}
