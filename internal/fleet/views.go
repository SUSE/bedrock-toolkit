package fleet

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// The views below are shared by fleet report and the fleet web app, so both show the same numbers.

// NoProduct stands for the product of a report from a version that didn't send it.
const NoProduct = "-"

// ReportProducts is the report's product split; a report from an older version counts as one
// product: its default, or NoProduct.
func ReportProducts(r Report) []ProductSummary {
	if len(r.Products) > 0 {
		return r.Products
	}
	p := r.Product
	if p == "" {
		p = NoProduct
	}
	return []ProductSummary{{Product: p, Users: r.Users, SpendUSD: r.SpendUSD}}
}

// ProductNames lists the report's products, its default first.
func ProductNames(r Report) []string {
	var out []string
	if r.Product != "" {
		out = append(out, r.Product)
	}
	for _, p := range ReportProducts(r) {
		if p.Product != r.Product && p.Product != NoProduct {
			out = append(out, p.Product)
		}
	}
	if len(out) == 0 {
		out = append(out, NoProduct)
	}
	return out
}

// AddCounts sums two counts.
func AddCounts(a, b Counts) Counts {
	return Counts{Onboarded: a.Onboarded + b.Onboarded, SetUp: a.SetUp + b.SetUp, Paused: a.Paused + b.Paused,
		IAMUsers: a.IAMUsers + b.IAMUsers, NearLimit: a.NearLimit + b.NearLimit}
}

// Active is a setup's active (at least $0.01 this month) and onboarded users from its daily usage
// file of month; ok is false without one.
func Active(u *usage.FleetUsage, month string) (active, onboarded int, ok bool) {
	if u == nil || u.Month != month {
		return 0, 0, false
	}
	for _, p := range u.Products {
		active += p.ActiveUsers
		onboarded += p.Onboarded
	}
	return active, onboarded, true
}

// ProductTotal is one product's installed setups, users and spend this month.
type ProductTotal struct {
	Product  string  `json:"product"`
	Setups   int     `json:"setups"`
	Users    Counts  `json:"users"`
	SpendUSD float64 `json:"spend_usd"`
}

// Totals sums the installed setups of reports.
type Totals struct {
	Setups   int     `json:"setups"`
	Users    Counts  `json:"users"`
	SpendUSD float64 `json:"spend_usd"`
	// Products is empty when no report names a product.
	Products []ProductTotal `json:"products,omitempty"`
}

// InstalledTotals sums the installed setups' users, and the spend of those that reported in month,
// overall and per product (the most spend first).
func InstalledTotals(reports []Report, month string) Totals {
	var t Totals
	by := map[string]*ProductTotal{}
	known := false
	for _, r := range reports {
		if r.Status != StatusActive {
			continue
		}
		t.Setups++
		t.Users = AddCounts(t.Users, r.Users)
		if r.Month == month {
			t.SpendUSD += r.SpendUSD
		}
		for _, p := range ReportProducts(r) {
			known = known || p.Product != NoProduct
			pt := by[p.Product]
			if pt == nil {
				pt = &ProductTotal{Product: p.Product}
				by[p.Product] = pt
			}
			pt.Setups++
			pt.Users = AddCounts(pt.Users, p.Users)
			if r.Month == month {
				pt.SpendUSD += p.SpendUSD
			}
		}
	}
	t.SpendUSD = cents(t.SpendUSD)
	if !known {
		return t
	}
	for _, pt := range by {
		pt.SpendUSD = cents(pt.SpendUSD)
		t.Products = append(t.Products, *pt)
	}
	sort.Slice(t.Products, func(i, j int) bool {
		if t.Products[i].SpendUSD != t.Products[j].SpendUSD {
			return t.Products[i].SpendUSD > t.Products[j].SpendUSD
		}
		return t.Products[i].Product < t.Products[j].Product
	})
	return t
}

// GroupSummary is one group's line of the by-group view.
type GroupSummary struct {
	Group   string   `json:"group"`
	Members []string `json:"members"`
	// Setups, Onboarded and SpendUSD count the group's installed setups, as fleet report does.
	Setups    int     `json:"setups"`
	Onboarded int     `json:"onboarded"`
	SpendUSD  float64 `json:"spend_usd"`
	// Active is the users who spent this month, from the setups' daily usage; nil when none sends it.
	Active *int `json:"active,omitempty"`
	// With a compare month (CompareGroup): TrackedUSD is this month's tracked spend of the group's
	// setups from their daily usage, CompareUSD the compare month's, ChangePercent between them.
	Compare       string   `json:"compare,omitempty"`
	TrackedUSD    *float64 `json:"tracked_usd,omitempty"`
	CompareUSD    *float64 `json:"compare_usd,omitempty"`
	ChangePercent *float64 `json:"change_percent,omitempty"`
}

// CompareGroup sets row's comparison of the group's tracked spend in cur (month's usage by Key)
// against prev (compare's) through the same day of the month (CompareDay), over every setup of the
// group that sent usage.
func CompareGroup(row *GroupSummary, g Group, reports []Report, cur, prev map[string]*usage.FleetUsage, month, compare string, at time.Time) {
	prev = Through(prev, CompareDay(month, at))
	now, was := 0.0, 0.0
	for _, r := range g.Keep(reports) {
		now += Tracked(cur[Key(r.Account, r.ID)], Pick{})
		was += Tracked(prev[Key(r.Account, r.ID)], Pick{})
	}
	now, was = cents(now), cents(was)
	row.Compare, row.TrackedUSD, row.CompareUSD, row.ChangePercent = compare, &now, &was, usage.Change(now, was)
}

// SummarizeGroup sums the group's installed setups of reports; us is month's daily usage by Key.
func SummarizeGroup(g Group, reports []Report, us map[string]*usage.FleetUsage, month string) GroupSummary {
	row := GroupSummary{Group: g.Name, Members: slices.Clone(g.Members)}
	if row.Members == nil {
		row.Members = []string{}
	}
	for _, r := range g.Keep(reports) {
		if r.Status != StatusActive {
			continue
		}
		row.Setups++
		row.Onboarded += r.Users.Onboarded
		u := us[Key(r.Account, r.ID)]
		if u != nil && u.Month == month {
			row.SpendUSD += Tracked(u, Pick{})
		} else if r.Month == month {
			row.SpendUSD += r.SpendUSD
		}
		if n, _, ok := Active(u, month); ok {
			if row.Active == nil {
				row.Active = new(int)
			}
			*row.Active += n
		}
	}
	row.SpendUSD = cents(row.SpendUSD)
	return row
}

// SortGroupSummaries orders groups by spend, highest first, then by name.
func SortGroupSummaries(groups []GroupSummary) {
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].SpendUSD != groups[j].SpendUSD {
			return groups[i].SpendUSD > groups[j].SpendUSD
		}
		return groups[i].Group < groups[j].Group
	})
}

// UserRow is one user of the by-user view.
type UserRow struct {
	Account   string `json:"account"`
	Name      string `json:"account_name,omitempty"`
	ID        string `json:"id"`
	DisplayID string `json:"display_id,omitempty"`
	Person
	// ForecastUSD is the user's end-of-month spend at their pace (PersonForecast).
	ForecastUSD *float64 `json:"forecast_usd,omitempty"`
}

// Display returns DisplayID when set, else ID.
func (u UserRow) Display() string {
	if u.DisplayID != "" {
		return u.DisplayID
	}
	return u.ID
}

// UserList is the by-user view.
type UserList struct {
	Users []UserRow `json:"users"`
	// NotListed are the installed setups with users that send counts only, and why.
	NotListed []string `json:"not_listed,omitempty"`
	// CountsOnly are the same setups, grouped by why.
	CountsOnly []CountsOnly `json:"counts_only,omitempty"`
}

// CountsOnly is the setups that send counts only for one reason (Why, with what to do), and their
// onboarded users.
type CountsOnly struct {
	Why       string   `json:"why"`
	Setups    []string `json:"setups"`
	Onboarded int      `json:"onboarded"`
}

// ListUsers lists the users of the installed setups of reports, by account, id and email; product
// keeps only that product's. names maps account IDs to names, if known.
func ListUsers(reports []Report, product string, names map[string]string) UserList {
	out := UserList{Users: []UserRow{}}
	reports = slices.Clone(reports)
	sort.SliceStable(reports, func(i, j int) bool {
		if reports[i].Account != reports[j].Account {
			return reports[i].Account < reports[j].Account
		}
		return reports[i].ID < reports[j].ID
	})
	for _, r := range reports {
		if r.Status != StatusActive || r.Users.Onboarded == 0 {
			continue
		}
		if len(r.People) == 0 {
			if product == "" || slices.ContainsFunc(ReportProducts(r), func(p ProductSummary) bool { return p.Product == product }) {
				why := NoPeopleWhy(r)
				out.NotListed = append(out.NotListed, fmt.Sprintf("%s/%s: %d onboarded, not listed (%s)", r.Account, r.Display(), r.Users.Onboarded, why))
				i := slices.IndexFunc(out.CountsOnly, func(c CountsOnly) bool { return c.Why == why })
				if i < 0 {
					out.CountsOnly, i = append(out.CountsOnly, CountsOnly{Why: why}), len(out.CountsOnly)
				}
				c := &out.CountsOnly[i]
				c.Setups, c.Onboarded = append(c.Setups, fmt.Sprintf("%s/%s (%d onboarded)", r.Account, r.Display(), r.Users.Onboarded)), c.Onboarded+r.Users.Onboarded
			}
			continue
		}
		people := slices.Clone(r.People)
		sort.Slice(people, func(i, j int) bool { return people[i].Email < people[j].Email })
		for _, p := range people {
			if product == "" || p.Product == product {
				out.Users = append(out.Users, UserRow{Account: r.Account, Name: names[r.Account], ID: r.ID, DisplayID: r.DisplayID, Person: p,
					ForecastUSD: PersonForecast(p, r)})
			}
		}
	}
	return out
}

// NoPeopleWhy is why a report with users lists none, and what to do. Versions after
// EmailsOptInUntil always send include_emails, so false is an opt-out; up to it, they send it only
// when it's true, so a missing one means the opt-in default, or a version before EmailsSince.
func NoPeopleWhy(r Report) string {
	switch {
	case r.IncludeEmails != nil && !*r.IncludeEmails:
		return "Their admins opted out with include_emails: false under report: in bedrock.yaml. To list them, an admin removes that line and runs bedrock-admin apply"
	case VersionBefore(r.Version, EmailsSince):
		return fmt.Sprintf("bedrock-admin %s can't list users. To list them, upgrade bedrock-admin and run bedrock-admin apply: releases after %s list users by default", r.Version, EmailsOptInUntil)
	}
	return fmt.Sprintf("bedrock-admin %s and earlier list users only with include_emails: true. To list them, upgrade bedrock-admin and run bedrock-admin apply: later releases list users by default (or set include_emails: true under report: and apply)", EmailsOptInUntil)
}

// Summary is one line on the setups: "18 setups (215 onboarded users) send counts only, so their
// users aren't listed. <why>".
func (c CountsOnly) Summary() string {
	n, them := fmt.Sprintf("%d setups (%d onboarded users) send", len(c.Setups), c.Onboarded), "their"
	if len(c.Setups) == 1 {
		n, them = fmt.Sprintf("1 setup (%d onboarded users) sends", c.Onboarded), "its"
	}
	return fmt.Sprintf("%s counts only, so %s users aren't listed. %s", n, them, c.Why)
}
