package web

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// datalistOver is how many values a picker lists in a <select>; longer lists become a text box
// with suggestions, so typing still narrows them.
const datalistOver = 50

// option is one value a filter offers. Accounts, on setup IDs, are the accounts that have the ID,
// so the ID list can follow the chosen account.
type option struct {
	Value, Label string
	Accounts     string
	Hidden       bool
}

// picker is a filter whose values come from the data the signed-in admin may see.
type picker struct {
	Name, Label, Selected string
	// All is the empty choice: "All", or "Pick an account" where one is needed.
	All      string
	Options  []option
	Datalist bool
}

// pickers are the report page's account, setup ID and product filters, from the setups and usage
// in v only, so a group admin is never offered an account or setup outside their groups. IDs
// stay listed for every account and are hidden (not dropped) when another account is chosen,
// so the page can show them again without asking the server.
func pickers(v *data.View, q query, names map[string]string) (account, id, product, region picker) {
	reports := v.Reports
	if q.Group != "" {
		for _, g := range v.Groups {
			if g.Name == q.Group {
				reports = g.Keep(v.Reports)
				break
			}
		}
	}
	ids := map[string]map[string]bool{}
	idDisp := map[string]string{}
	accounts := map[string]bool{}
	products := map[string]bool{}
	for _, r := range reports {
		accounts[r.Account] = true
		if ids[r.ID] == nil {
			ids[r.ID] = map[string]bool{}
		}
		ids[r.ID][r.Account] = true
		if r.DisplayID != "" || idDisp[r.ID] == "" {
			idDisp[r.ID] = r.Display()
		}
		for _, p := range r.People {
			if p.Product != "" {
				products[p.Product] = true
			}
		}
	}
	regions := map[string]bool{}
	for _, m := range v.Usage {
		us := usageOf(m, reports)
		for _, p := range fleet.UsageProducts(us) {
			products[p] = true
		}
		for _, r := range fleet.UsageByRegion(us, "") {
			if r.Key != usage.UnknownRegion {
				regions[r.Key] = true
			}
		}
	}
	account = picker{Name: "account", Label: "Account", All: "All", Selected: strings.Join(q.Accounts, ",")}
	for _, a := range slices.Sorted(maps.Keys(accounts)) {
		account.Options = append(account.Options, option{Value: a, Label: accountLabel(names, a)})
	}
	id = picker{Name: "id", Label: "Setup", All: "All", Selected: strings.Join(q.IDs, ",")}
	for _, i := range slices.Sorted(maps.Keys(ids)) {
		in := slices.Sorted(maps.Keys(ids[i]))
		hide := len(q.Accounts) > 0 && !slices.ContainsFunc(in, func(a string) bool { return slices.Contains(q.Accounts, a) })
		id.Options = append(id.Options, option{Value: i, Label: idDisp[i], Accounts: strings.Join(in, " "), Hidden: hide && !slices.Contains(q.IDs, i)})
	}
	product = picker{Name: "product", Label: "Product", All: "All", Selected: q.Product}
	for _, p := range slices.Sorted(maps.Keys(products)) {
		product.Options = append(product.Options, option{Value: p, Label: p})
	}
	region = picker{Name: "call_region", Label: "Called from", All: "All regions", Selected: q.CallRegion}
	for _, r := range slices.Sorted(maps.Keys(regions)) {
		region.Options = append(region.Options, option{Value: r, Label: r})
	}
	if q.By == "user" && len(q.Status) == 0 {
		account.All = "Pick an account"
	}
	for _, p := range []*picker{&account, &id, &product, &region} {
		p.Datalist = len(p.Options) > datalistOver
		// A value from the URL that isn't offered (several accounts, or one the page refuses)
		// stays as it is, so the page shows the same error and the form sends it back unchanged.
		if p.Selected != "" && !slices.ContainsFunc(p.Options, func(o option) bool { return o.Value == p.Selected }) {
			p.Options = append(p.Options, option{Value: p.Selected, Label: p.Selected})
		}
	}
	return account, id, product, region
}

// dataMonths are the months the app keeps that have a report or usage in v, newest first, always
// with the current month so carry-over and "Show <current month>" work before it has data.
func dataMonths(v *data.View, cur string) []string {
	kept := fleet.LastMonths(cur, data.Months)
	have := map[string]bool{cur: true}
	for _, r := range v.Reports {
		have[r.Month] = true
	}
	for m, u := range v.Usage {
		if len(usageOf(u, v.Reports)) > 0 {
			have[m] = true
		}
	}
	var out []string
	for _, m := range slices.Backward(kept) {
		if have[m] {
			out = append(out, m)
		}
	}
	return out
}

// hasMonthData reports whether v has a report or usage file in month.
func hasMonthData(v *data.View, month string) bool {
	for _, r := range v.Reports {
		if r.Month == month {
			return true
		}
	}
	return len(usageOf(v.Usage[month], v.Reports)) > 0
}

// fallbackMonth resolves a requested month against avail (newest first, cur at index 0).
// If requested is empty or in avail, it is returned unchanged. Otherwise it falls back to the
// newest month in avail with data (or cur if none has data) and returns a notice explaining why.
func fallbackMonth(requested string, avail []string, cur string, curHasData bool) (string, string) {
	if requested == "" || slices.Contains(avail, requested) {
		return requested, ""
	}
	target := cur
	if !curHasData && len(avail) > 1 {
		target = avail[1]
	} else if len(avail) > 0 {
		target = avail[0]
	}
	return target, fmt.Sprintf("No data for %s, so this is %s.", longMonth(requested), longMonth(target))
}

// monthCounts are the choices for how many months the months view shows.
func monthCounts(picked int) []int {
	out := []int{1, 2, 3, 6, 12, data.Months}
	if !slices.Contains(out, picked) {
		out = append(out, picked)
		slices.Sort(out)
	}
	return out
}

// accountsOf are the reports' accounts, sorted, each once.
func accountsOf(reports []fleet.Report) []string {
	var out []string
	for _, r := range reports {
		out = append(out, r.Account)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
