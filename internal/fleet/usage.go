package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// ReadUsage reads the daily usage of month of every reported setup, keyed by Key(account, id), in
// parallel (bounded). Setups without a usage file (older versions, or the Lambda hasn't run yet)
// are missing from the map; so are files S3 denies, as it does for a missing key when the reader
// may not list it.
func ReadUsage(ctx context.Context, r Reader, bucket, month string, reports []Report) (map[string]*usage.FleetUsage, error) {
	got := make([]*usage.FleetUsage, len(reports))
	errs := make([]error, len(reports))
	forEach(len(reports), func(i int) {
		key := UsageKey(reports[i].Account, reports[i].ID, month)
		g, err := r.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if awsx.IsNotFound(err) || awsx.IsAccessDenied(err) {
			return
		}
		if err != nil {
			errs[i] = fmt.Errorf("reading s3://%s/%s: %w", bucket, key, err)
			return
		}
		var u usage.FleetUsage
		err = json.NewDecoder(g.Body).Decode(&u)
		_ = g.Body.Close()
		if err != nil {
			errs[i] = fmt.Errorf("s3://%s/%s: not a usage file: %w", bucket, key, err)
			return
		}
		got[i] = &u
	})
	out := map[string]*usage.FleetUsage{}
	for i, rep := range reports {
		if errs[i] != nil {
			return nil, errs[i]
		}
		if got[i] != nil {
			out[Key(rep.Account, rep.ID)] = got[i]
		}
	}
	return out, nil
}

// OwnUsage returns, keyed like ReadUsage, the usage file of each report's own month, which is
// what UseTrackedSpend needs: us holds the files of month, so only reports of another month (the
// last month's, until their setups report again) are read.
func OwnUsage(ctx context.Context, r Reader, bucket, month string, reports []Report, us map[string]*usage.FleetUsage) (map[string]*usage.FleetUsage, error) {
	out := map[string]*usage.FleetUsage{}
	other := map[string][]Report{}
	for _, rep := range reports {
		switch {
		case rep.Month == month:
			if u := us[Key(rep.Account, rep.ID)]; u != nil {
				out[Key(rep.Account, rep.ID)] = u
			}
		case rep.Month != "":
			other[rep.Month] = append(other[rep.Month], rep)
		}
	}
	for _, m := range slices.Sorted(maps.Keys(other)) {
		got, err := ReadUsage(ctx, r, bucket, m, other[m])
		if err != nil {
			return nil, err
		}
		maps.Copy(out, got)
	}
	return out, nil
}

// SpendFromUsage marks a report whose spend comes from its daily usage.
const SpendFromUsage = "usage"

// UsageFreshness is how far a usage file's cost export (as_of) may lag the report for
// UseTrackedSpend to use it: AWS delivers the export up to a day late.
const UsageFreshness = 48 * time.Hour

// UseTrackedSpend replaces each report's spend, and its products' spend, with the tracked spend of
// the setup's usage file of the report's month. Budgets filter by the user's email only, so a person
// in two setups of one account counts in both setups' budgets; the usage file counts only spend
// through the setup's own roles. Reports without such a file, or whose file's cost export is more
// than UsageFreshness older than the report (the export stopped), keep their budgets' spend.
func UseTrackedSpend(reports []Report, us map[string]*usage.FleetUsage) {
	for i := range reports {
		r := &reports[i]
		u := us[Key(r.Account, r.ID)]
		if u == nil || u.Month != r.Month {
			continue
		}
		if asOf, err := time.Parse(time.RFC3339, u.AsOf); err != nil || r.ReportedAt.Sub(asOf) > UsageFreshness {
			continue
		}
		tracked := map[string]float64{}
		total := 0.0
		for _, p := range u.Products {
			name := p.Product
			if name == usage.NoProduct {
				name = r.Product
			}
			tracked[name] += p.TrackedUSD
			total += p.TrackedUSD
		}
		products := slices.Clone(r.Products)
		for j := range products {
			products[j].SpendUSD = cents(tracked[products[j].Product])
			delete(tracked, products[j].Product)
		}
		if len(r.Products) > 0 {
			for _, p := range slices.Sorted(maps.Keys(tracked)) {
				products = append(products, ProductSummary{Product: p, SpendUSD: cents(tracked[p])})
			}
			sort.SliceStable(products, func(a, b int) bool { return products[a].SpendUSD > products[b].SpendUSD })
		}
		r.Products, r.SpendUSD, r.SpendFrom = products, cents(total), SpendFromUsage
	}
}

// ProductUsage is one product's month across setups.
type ProductUsage struct {
	Product     string  `json:"product"`
	Setups      int     `json:"setups"`
	ActiveUsers int     `json:"active_users"`
	Onboarded   int     `json:"onboarded"`
	TrackedUSD  float64 `json:"tracked_usd"`
}

// DayUsage is one day across setups.
type DayUsage struct {
	Date        string  `json:"date"`
	ActiveUsers int     `json:"active_users"`
	TrackedUSD  float64 `json:"tracked_usd"`
	Partial     bool    `json:"partial"`
}

// UsageByProduct sums the setups' month per product, most spend first, of the usage pick keeps.
// With a call region, a product's onboarded users are all of them, wherever they call from.
func UsageByProduct(us map[string]*usage.FleetUsage, pick Pick) []ProductUsage {
	by := map[string]*ProductUsage{}
	for _, u := range us {
		for _, p := range u.Products {
			active, usd, ok := pick.take(p)
			if !ok {
				continue
			}
			t := by[p.Product]
			if t == nil {
				t = &ProductUsage{Product: p.Product}
				by[p.Product] = t
			}
			t.Setups++
			t.ActiveUsers += active
			t.Onboarded += p.Onboarded
			t.TrackedUSD += usd
		}
	}
	out := make([]ProductUsage, 0, len(by))
	for _, t := range by {
		t.TrackedUSD = cents(t.TrackedUSD)
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TrackedUSD != out[j].TrackedUSD {
			return out[i].TrackedUSD > out[j].TrackedUSD
		}
		return out[i].Product < out[j].Product
	})
	return out
}

// UsageByDay sums the setups per day of month, through today, of the usage pick keeps. Days from
// UsageAsOf on are partial in the current month.
func UsageByDay(us map[string]*usage.FleetUsage, month string, pick Pick, now time.Time) []DayUsage {
	by := map[string]*DayUsage{}
	oldest, _ := time.Parse(time.RFC3339, UsageAsOf(us))
	for _, u := range us {
		if u == nil {
			continue
		}
		for _, d := range u.Days {
			t := by[d.Date]
			if t == nil {
				t = &DayUsage{Date: d.Date}
				by[d.Date] = t
			}
			if pick == (Pick{}) {
				t.ActiveUsers += d.ActiveUsers
				t.TrackedUSD += d.TrackedUSD
				continue
			}
			for _, p := range d.Products {
				if active, usd, ok := pick.take(p); ok {
					t.ActiveUsers += active
					t.TrackedUSD += usd
				}
			}
		}
	}
	partial := usage.PartialFrom(month, oldest, now)
	var out []DayUsage
	for _, date := range usage.Dates(month, now) {
		d := DayUsage{Date: date}
		if t := by[date]; t != nil {
			d = *t
		}
		d.TrackedUSD = cents(d.TrackedUSD)
		d.Partial = partial != "" && date >= partial
		out = append(out, d)
	}
	return out
}

// UsageProducts is every product in the setups' usage, sorted.
func UsageProducts(us map[string]*usage.FleetUsage) []string {
	set := map[string]bool{}
	for _, u := range us {
		for _, p := range u.Products {
			set[p.Product] = true
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// UsageAsOf is the oldest export time of the setups whose export is current, or "": a file more
// than UsageFreshness behind the newest one (an export that stopped, or a setup that moved) doesn't
// hold the others back; StoppedExports names those.
func UsageAsOf(us map[string]*usage.FleetUsage) string {
	newest := ""
	for _, u := range us {
		if u != nil && u.AsOf > newest {
			newest = u.AsOf
		}
	}
	t, err := time.Parse(time.RFC3339, newest)
	if err != nil {
		return ""
	}
	oldest := newest
	for _, u := range us {
		if a, err := time.Parse(time.RFC3339, u.AsOf); err == nil && t.Sub(a) <= UsageFreshness && u.AsOf < oldest {
			oldest = u.AsOf
		}
	}
	return oldest
}

// Stopped is an installed setup whose cost export stopped: its usage file of the month was last
// read at AsOf, more than UsageFreshness before the other setups' files.
type Stopped struct {
	Account string `json:"account"`
	ID      string `json:"id"`
	AsOf    string `json:"as_of"`
}

// StoppedExports is the installed setups among reports whose usage file in us lags by more than
// UsageFreshness, oldest first: behind the newest file, or behind the setup's own last report (up
// to the end of the file's month), so one setup alone in view is checked too.
func StoppedExports(reports []Report, us map[string]*usage.FleetUsage) []Stopped {
	newest := ""
	for _, u := range us {
		if u != nil && u.AsOf > newest {
			newest = u.AsOf
		}
	}
	t, _ := time.Parse(time.RFC3339, newest)
	var out []Stopped
	for _, r := range reports {
		u := us[Key(r.Account, r.ID)]
		if r.Status != StatusActive || u == nil {
			continue
		}
		a, err := time.Parse(time.RFC3339, u.AsOf)
		if err != nil {
			continue
		}
		ref := t
		if end, err := time.Parse("2006-01", u.Month); err == nil && !r.ReportedAt.IsZero() {
			ref = maxTime(ref, minTime(r.ReportedAt, end.AddDate(0, 1, 0)))
		}
		if ref.Sub(a) > UsageFreshness {
			out = append(out, Stopped{Account: r.Account, ID: r.ID, AsOf: u.AsOf})
		}
	}
	slices.SortFunc(out, func(a, b Stopped) int {
		return cmp.Or(cmp.Compare(a.AsOf, b.AsOf), cmp.Compare(a.Account, b.Account), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// MonthUsage is one month across setups.
type MonthUsage struct {
	Month       string  `json:"month"`
	Setups      int     `json:"setups"`
	ActiveUsers int     `json:"active_users"`
	Onboarded   int     `json:"onboarded"`
	TrackedUSD  float64 `json:"tracked_usd"`
	// Partial is the current month, still being billed.
	Partial bool `json:"partial"`
}

// UsageByMonth sums each month's setups (byMonth: month to ReadUsage's result), in months' order,
// of the usage pick keeps. A month without data has zeros.
func UsageByMonth(byMonth map[string]map[string]*usage.FleetUsage, months []string, pick Pick, now time.Time) []MonthUsage {
	out := make([]MonthUsage, 0, len(months))
	for _, m := range months {
		mu := MonthUsage{Month: m, Partial: m == now.UTC().Format("2006-01")}
		for _, p := range UsageByProduct(byMonth[m], pick) {
			mu.ActiveUsers += p.ActiveUsers
			mu.Onboarded += p.Onboarded
			mu.TrackedUSD += p.TrackedUSD
		}
		for _, u := range byMonth[m] {
			if pick == (Pick{}) || slices.ContainsFunc(u.Products, func(p usage.FleetProduct) bool { _, _, ok := pick.take(p); return ok }) {
				mu.Setups++
			}
		}
		mu.TrackedUSD = cents(mu.TrackedUSD)
		out = append(out, mu)
	}
	return out
}

// LastMonths is the n months up to and including last (YYYY-MM), oldest first.
func LastMonths(last string, n int) []string {
	t, err := time.Parse("2006-01", last)
	if err != nil || n < 1 {
		return nil
	}
	out := make([]string, n)
	for i := range n {
		out[n-1-i] = t.AddDate(0, -i, 0).Format("2006-01")
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
