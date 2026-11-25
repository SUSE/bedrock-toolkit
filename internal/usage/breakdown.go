package usage

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
)

// UnknownRegion stands for spend without a region: a cost export without product_region_code and
// product['region'], or data from a version that didn't send regions.
const UnknownRegion = "unknown"

// RegionOf is the region a line was called from, or UnknownRegion.
func RegionOf(l Line) string { return cmp.Or(l.Region, UnknownRegion) }

// ModelOf is a line's model, or "(unknown)".
func ModelOf(l Line) string { return cmp.Or(l.Model, "(unknown)") }

// KeyRow is one region's or model's tracked spend: the users who spent at least MinUSD there.
type KeyRow struct {
	Key         string  `json:"key"`
	ActiveUsers int     `json:"active_users"`
	SpentUSD    float64 `json:"spent_usd"`
}

func addTo(m map[string]map[string]float64, user, key string, v float64) {
	if m[user] == nil {
		m[user] = map[string]float64{}
	}
	m[user][key] += v
}

// amounts is m as amounts, the most first; nil when empty.
func amounts(m map[string]float64) []Amount {
	if len(m) == 0 {
		return nil
	}
	out := make([]Amount, 0, len(m))
	for k, v := range m {
		out = append(out, Amount{k, round2(v)})
	}
	sortAmounts(out)
	return out
}

func sortAmounts(a []Amount) {
	sort.Slice(a, func(i, j int) bool {
		if a[i].USD != a[j].USD {
			return a[i].USD > a[j].USD
		}
		return a[i].Key < a[j].Key
	})
}

// byKey sums the users' split (regions or models), the most spend first.
func byKey(users []UserRow, split func(UserRow) []Amount) []KeyRow {
	by := map[string]*KeyRow{}
	for _, u := range users {
		for _, a := range split(u) {
			r := by[a.Key]
			if r == nil {
				r = &KeyRow{Key: a.Key}
				by[a.Key] = r
			}
			r.SpentUSD += a.USD
			if a.USD >= MinUSD {
				r.ActiveUsers++
			}
		}
	}
	out := make([]KeyRow, 0, len(by))
	for _, k := range slices.Sorted(maps.Keys(by)) {
		r := *by[k]
		r.SpentUSD = round2(r.SpentUSD)
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SpentUSD > out[j].SpentUSD })
	return out
}

// Change is the change from was to now in percent; nil when was is zero.
func Change(now, was float64) *float64 {
	if was == 0 {
		return nil
	}
	v := (now - was) / was * 100
	v = float64(int64(v*10+copysign(0.5, v))) / 10
	return &v
}

func copysign(v, sign float64) float64 {
	if sign < 0 {
		return -v
	}
	return v
}

// ChangeText is Change as "+12.5%", "-3%", "new" (nothing before) or "-" (nothing either time).
func ChangeText(now, was float64) string {
	c := Change(now, was)
	switch {
	case c != nil:
		return fmt.Sprintf("%+.1f%%", *c)
	case now > 0:
		return "new"
	}
	return "-"
}

// writeKeys prints the region or model table, with the compare month's spend and the change when
// cmp is set.
func (r MonthReport) writeKeys(w io.Writer, title string, rows []KeyRow, cmp *MonthReport, cmpRows []KeyRow) {
	head := []string{title, "ACTIVE", "SPENT"}
	if cmp != nil {
		head = append(head, cmp.Label(), "CHANGE")
	}
	was := map[string]float64{}
	for _, c := range cmpRows {
		was[c.Key] = c.SpentUSD
	}
	keys := []string{}
	for _, k := range rows {
		keys = append(keys, k.Key)
	}
	for _, c := range cmpRows {
		if !slices.Contains(keys, c.Key) {
			rows = append(rows, KeyRow{Key: c.Key})
			keys = append(keys, c.Key)
		}
	}
	top := 0.0
	for _, k := range rows {
		top = max(top, k.SpentUSD)
	}
	table, bars := [][]string{head}, []string{""}
	for _, k := range rows {
		row := []string{k.Key, fmt.Sprint(k.ActiveUsers), cents(k.SpentUSD)}
		if cmp != nil {
			row = append(row, cents(was[k.Key]), ChangeText(k.SpentUSD, was[k.Key]))
		}
		table = append(table, row)
		bars = append(bars, Bar(k.SpentUSD, top, 20))
	}
	total := []string{"Tracked total", fmt.Sprint(r.ActiveUsers), cents(r.TrackedUSD)}
	if cmp != nil {
		total = append(total, cents(cmp.TrackedUSD), ChangeText(r.TrackedUSD, cmp.TrackedUSD))
	}
	table = append(table, total)
	bars = append(bars, "")
	if len(rows) == 0 {
		fmt.Fprintln(w, "(no tracked spend)")
		return
	}
	WriteTable(w, table, bars)
}

// Label names r as a compare month: the month, and the days it's cut to when it's compared with
// the current month through the same day (Through set on a past month).
func (r MonthReport) Label() string {
	if r.Current || r.Through == "" {
		return r.Month
	}
	return r.Month + " 1-" + strings.TrimLeft(r.Through[len(r.Through)-2:], "0")
}

// CutTo keeps the lines that started on or before day of the month.
func CutTo(lines []Line, day int) []Line {
	var out []Line
	for _, l := range lines {
		if l.Start.UTC().Day() <= day {
			out = append(out, l)
		}
	}
	return out
}
