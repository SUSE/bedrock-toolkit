package usage

import (
	"cmp"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// UsagePrefix is where a personal role's daily usage files live in the cost export bucket; the role
// may read only its own prefix.
func UsagePrefix(id, role string) string { return policy.UserUsagePrefix(id, role) }

// UsageKey is a personal role's usage file of one month.
func UsageKey(id, role, month string) string { return UsagePrefix(id, role) + month + ".json" }

// UserFile is one user's spend of one month, per day and model, written daily by the Lambda so the
// user's own role can read it (users can't read the cost export).
type UserFile struct {
	Month      string   `json:"month"`
	UpdatedAt  string   `json:"updated_at"`
	ExportAsOf string   `json:"export_as_of,omitempty"`
	Role       string   `json:"role"`
	Days       []DayUSD `json:"days"`
	Models     []Amount `json:"models"`
	TotalUSD   float64  `json:"total_usd"`
}

// DayUSD is the spend of one day.
type DayUSD struct {
	Date string  `json:"date"`
	USD  float64 `json:"usd"`
}

// UserFiles builds every user's file of month, also for users without spend. Days list only days
// with spend.
func UserFiles(month, id string, lines []Line, users []User, now time.Time) []UserFile {
	set := newUserSet(users)
	type acc struct{ days, models map[string]float64 }
	by := map[string]*acc{}
	var latest time.Time
	for _, l := range lines {
		if l.Start.After(latest) {
			latest = l.Start
		}
		u, kind := set.classify(l, id)
		if kind != kindTracked {
			continue
		}
		k := strings.ToLower(u.Email)
		if by[k] == nil {
			by[k] = &acc{map[string]float64{}, map[string]float64{}}
		}
		by[k].days[l.Start.UTC().Format("2006-01-02")] += l.Cost
		by[k].models[l.Model] += l.Cost
	}
	asOf := ""
	if !latest.IsZero() {
		asOf = latest.UTC().Format(time.RFC3339)
	}
	var out []UserFile
	for _, u := range users {
		f := UserFile{Month: month, UpdatedAt: now.UTC().Format(time.RFC3339), ExportAsOf: asOf, Role: u.Role,
			Days: []DayUSD{}, Models: []Amount{}}
		if a := by[strings.ToLower(u.Email)]; a != nil {
			for _, d := range slices.Sorted(maps.Keys(a.days)) {
				f.Days = append(f.Days, DayUSD{d, round2(a.days[d])})
				f.TotalUSD += a.days[d]
			}
			for m, v := range a.models {
				f.Models = append(f.Models, Amount{m, round2(v)})
			}
			sort.Slice(f.Models, func(i, j int) bool { return f.Models[i].USD > f.Models[j].USD })
		}
		f.TotalUSD = round2(f.TotalUSD)
		out = append(out, f)
	}
	return out
}

// FleetUsageSchema is the version of FleetUsage.
const FleetUsageSchema = 1

// FleetUsage is a setup's tracked spend of one month per day and product, without emails, written
// daily by the Lambda to the central report bucket.
type FleetUsage struct {
	Schema  int    `json:"schema"`
	Account string `json:"account"`
	ID      string `json:"id"`
	Month   string `json:"month"`
	// AsOf is the start of the newest Bedrock cost line read: the last charge, which is old for a
	// setup with little use, so it says nothing about how fresh the file is.
	AsOf string `json:"as_of,omitempty"`
	// UpdatedAt is when the daily run wrote the file, and ExportAt when AWS last wrote the cost
	// export it read; both missing in files from versions before they were added.
	UpdatedAt string `json:"updated_at,omitempty"`
	ExportAt  string `json:"export_at,omitempty"`
	// Written is the object's S3 LastModified, set by readers: when the file was written, for files
	// without UpdatedAt.
	Written  time.Time      `json:"-"`
	Days     []FleetDay     `json:"days"`
	Products []FleetProduct `json:"products"`
	// People are each user's spend, by personal role, for the web app's My usage page. Only when
	// the setup reports emails (the role name holds the user's name); missing in files from
	// versions before it was added.
	People []FleetPerson `json:"people,omitempty"`
}

// Refreshed is when the daily run last wrote the file: UpdatedAt, else the S3 time, else (neither
// known) the last charge. Zero if none is.
func (u *FleetUsage) Refreshed() time.Time {
	if t, err := time.Parse(time.RFC3339, u.UpdatedAt); err == nil {
		return t
	}
	if !u.Written.IsZero() {
		return u.Written.UTC()
	}
	t, _ := time.Parse(time.RFC3339, u.AsOf)
	return t
}

// Exported is ExportAt, zero when unknown.
func (u *FleetUsage) Exported() time.Time {
	t, _ := time.Parse(time.RFC3339, u.ExportAt)
	return t
}

// FleetPerson is one user's spend of the month, per day (days with spend) and model.
type FleetPerson struct {
	Role       string   `json:"role"`
	TrackedUSD float64  `json:"tracked_usd"`
	Days       []DayUSD `json:"days"`
	Models     []Amount `json:"models"`
}

// FleetPeople are the users' files as FleetUsage.People, without users who have no role.
func FleetPeople(files []UserFile) []FleetPerson {
	var out []FleetPerson
	for _, f := range files {
		if f.Role != "" {
			out = append(out, FleetPerson{Role: f.Role, TrackedUSD: f.TotalUSD, Days: f.Days, Models: f.Models})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Role < out[j].Role })
	return out
}

// FleetDay is one day of a setup.
type FleetDay struct {
	Date        string         `json:"date"`
	ActiveUsers int            `json:"active_users"`
	TrackedUSD  float64        `json:"tracked_usd"`
	Products    []FleetProduct `json:"products"`
}

// FleetProduct is one product's users and spend, in a month or a day (Onboarded only in a month).
// Regions and Models split them by the region called from and by model; they are missing in files
// from versions before they were added. A user counts in every region and model they spent at least
// MinUSD in. Each user has one product, so the splits add up across products.
type FleetProduct struct {
	Product     string       `json:"product"`
	ActiveUsers int          `json:"active_users"`
	Onboarded   int          `json:"onboarded,omitempty"`
	TrackedUSD  float64      `json:"tracked_usd"`
	Regions     []FleetSlice `json:"regions,omitempty"`
	Models      []FleetSlice `json:"models,omitempty"`
}

// FleetSlice is the users and spend of one region or model.
type FleetSlice struct {
	Key         string  `json:"key"`
	ActiveUsers int     `json:"active_users"`
	TrackedUSD  float64 `json:"tracked_usd"`
}

// cell is a user's spend in one day, region and model.
type cell struct{ day, region, model string }

// slices sums the users' spend per key (region or model), the most spend first; a user is active in
// a key with at least MinUSD there.
func fleetSlices(users map[string]map[string]float64) []FleetSlice {
	by := map[string]*FleetSlice{}
	for _, keys := range users {
		for k, v := range keys {
			s := by[k]
			if s == nil {
				s = &FleetSlice{Key: k}
				by[k] = s
			}
			s.TrackedUSD += v
			if v >= MinUSD {
				s.ActiveUsers++
			}
		}
	}
	out := make([]FleetSlice, 0, len(by))
	for _, k := range slices.Sorted(maps.Keys(by)) {
		s := *by[k]
		if s.TrackedUSD = round2(s.TrackedUSD); s.TrackedUSD == 0 {
			continue
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TrackedUSD > out[j].TrackedUSD })
	return out
}

// BuildFleetUsage sums lines per day and product for the central report. Active means at least MinUSD
// that day (per day) or that month (per product).
func BuildFleetUsage(account, id, month string, lines []Line, users []User, now time.Time) FleetUsage {
	s := DailySpend(id, lines, users)
	f := FleetUsage{Schema: FleetUsageSchema, Account: account, ID: id, Month: month, UpdatedAt: now.UTC().Format(time.RFC3339),
		Days: []FleetDay{}, Products: []FleetProduct{}}
	if !s.Latest.IsZero() {
		f.AsOf = s.Latest.UTC().Format(time.RFC3339)
	}
	// Each user's spend per day, region and model, for the splits.
	set := newUserSet(users)
	cells := map[string]map[cell]float64{}
	for _, l := range lines {
		u, kind := set.classify(l, id)
		if kind != kindTracked {
			continue
		}
		k := strings.ToLower(u.Email)
		if cells[k] == nil {
			cells[k] = map[cell]float64{}
		}
		cells[k][cell{l.Start.UTC().Format("2006-01-02"), RegionOf(l), ModelOf(l)}] += l.Cost
	}
	// split sums the product's users' spend per region and per model, on day (or the month for "").
	split := func(product, day string) (regions, models []FleetSlice) {
		rs, ms := map[string]map[string]float64{}, map[string]map[string]float64{}
		for _, u := range users {
			if cmp.Or(u.Product, NoProduct) != product {
				continue
			}
			k := strings.ToLower(u.Email)
			for c, v := range cells[k] {
				if day != "" && c.day != day {
					continue
				}
				addTo(rs, k, c.region, v)
				addTo(ms, k, c.model, v)
			}
		}
		regions, models = fleetSlices(rs), fleetSlices(ms)
		if len(regions) == 0 {
			return nil, nil
		}
		return regions, models
	}
	products := map[string]*FleetProduct{}
	for _, u := range users {
		p := u.Product
		if p == "" {
			p = NoProduct
		}
		fp := products[p]
		if fp == nil {
			fp = &FleetProduct{Product: p}
			products[p] = fp
		}
		fp.Onboarded++
		total := 0.0
		for _, v := range s.Users[strings.ToLower(u.Email)] {
			total += v
		}
		fp.TrackedUSD += total
		if total >= MinUSD {
			fp.ActiveUsers++
		}
	}
	for _, p := range slices.Sorted(maps.Keys(products)) {
		fp := *products[p]
		fp.TrackedUSD = round2(fp.TrackedUSD)
		fp.Regions, fp.Models = split(p, "")
		f.Products = append(f.Products, fp)
	}
	for _, date := range Dates(month, now) {
		d := FleetDay{Date: date, Products: []FleetProduct{}}
		day := map[string]*FleetProduct{}
		for _, u := range users {
			v := s.Users[strings.ToLower(u.Email)][date]
			if v == 0 {
				continue
			}
			p := u.Product
			if p == "" {
				p = NoProduct
			}
			if day[p] == nil {
				day[p] = &FleetProduct{Product: p}
			}
			day[p].TrackedUSD += v
			d.TrackedUSD += v
			if v >= MinUSD {
				day[p].ActiveUsers++
				d.ActiveUsers++
			}
		}
		for _, p := range slices.Sorted(maps.Keys(day)) {
			fp := *day[p]
			fp.TrackedUSD = round2(fp.TrackedUSD)
			fp.Regions, fp.Models = split(p, date)
			d.Products = append(d.Products, fp)
		}
		d.TrackedUSD = round2(d.TrackedUSD)
		f.Days = append(f.Days, d)
	}
	return f
}

// UserRegions is each user's regions called from in lines (by lower-case email), the most spend
// first; only regions with at least MinUSD.
func UserRegions(id string, lines []Line, users []User) map[string][]string {
	set := newUserSet(users)
	by := map[string]map[string]float64{}
	for _, l := range lines {
		if u, kind := set.classify(l, id); kind == kindTracked {
			addTo(by, strings.ToLower(u.Email), RegionOf(l), l.Cost)
		}
	}
	out := map[string][]string{}
	for k, m := range by {
		for _, a := range amounts(m) {
			if a.USD >= MinUSD {
				out[k] = append(out[k], a.Key)
			}
		}
	}
	return out
}
