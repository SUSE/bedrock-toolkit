package web

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
)

// attention is one thing in the top bar's Needs attention list: how many, what, and the page that
// lists them (the dashboard cards' targets).
type attention struct {
	Count int
	Text  string
	Href  string
}

// attentionOf is what needs an admin's attention in their scope now: installed setups without a
// report for a day, setups that still report but whose daily usage stopped (each setup counted
// once, as its status badge shows it), and paused users and users near their limit, counted as
// the dashboard does.
func attentionOf(v *data.View, now time.Time) []attention {
	month := now.UTC().Format("2006-01")
	reports, _ := fleet.HideRemoved(v.Reports, month)
	stoppedBy := stoppedCauses(fleet.StoppedUsage(reports, usageOf(v.Usage[month], reports), v.Own(), month, now))
	var stale, stopped, paused, near int
	for _, r := range v.Reports {
		if r.Status != fleet.StatusActive {
			continue
		}
		switch {
		case fleet.Stale(r, now):
			stale++
		case stoppedBy[fleet.Key(r.Account, r.ID)] != "":
			stopped++
		}
		paused += r.Users.Paused
		near += r.Users.NearLimit
	}
	plural := func(n int, one, many string) string {
		if n == 1 {
			return one
		}
		return many
	}
	var out []attention
	if stale > 0 {
		out = append(out, attention{stale, fmt.Sprintf("%d %s with no report for over 24 h", stale, plural(stale, "setup", "setups")),
			"/setups?reporting=stale"})
	}
	if stopped > 0 {
		out = append(out, attention{stopped, fmt.Sprintf("%d %s stopped sending daily usage", stopped, plural(stopped, "setup", "setups")),
			"/setups?reporting=stopped"})
	}
	if paused > 0 {
		out = append(out, attention{paused, fmt.Sprintf("%d %s paused", paused, plural(paused, "user", "users")), "/users?status=paused"})
	}
	if near > 0 {
		out = append(out, attention{near, fmt.Sprintf("%d %s near the limit (≥ %d%%)", near, plural(near, "user", "users"), fleet.NearLimitPercent),
			"/users?dir=desc&sort=limit-used&status=near"})
	}
	return out
}

// AttentionCount is the number of things in the Needs attention list.
func (pg page) AttentionCount() int {
	n := 0
	for _, a := range pg.Attention {
		n += a.Count
	}
	return n
}

// ScopeChip is the top bar's scope, what the person sees, never the page: "Global admin", the first
// group (else account or setup) and how many more groups and accounts, or a Bedrock user's setup.
func (pg page) ScopeChip() string {
	more := func(n int) string {
		if n > 0 {
			return fmt.Sprintf(" +%d", n)
		}
		return ""
	}
	switch {
	case pg.Global:
		return "Global admin"
	case len(pg.Groups) > 0:
		return "Group: " + pg.Groups[0] + more(len(pg.Groups)-1+len(pg.AccountAdmin))
	case len(pg.AccountAdmin) > 0:
		kind := "Account: "
		if strings.Contains(pg.AccountAdmin[0], "/") {
			kind = "Setup: "
		}
		return kind + pg.AccountAdmin[0] + more(len(pg.AccountAdmin)-1)
	case pg.HasMe:
		return "Bedrock user · " + pg.Self
	}
	return "No access"
}

// Role is the admin's role in words: "Global admin", "Group admin: a, b", "Account admin: eu",
// "Setup: 111122223333/dev", or a combination separated by " · ".
func (pg page) Role() string {
	if pg.Global {
		return "Global admin"
	}
	var out []string
	if len(pg.Groups) > 0 {
		out = append(out, "Group admin: "+strings.Join(pg.Groups, ", "))
	}
	var accts, setups []string
	for _, a := range pg.AccountAdmin {
		if strings.Contains(a, "/") {
			setups = append(setups, a)
		} else {
			accts = append(accts, a)
		}
	}
	if len(accts) > 0 {
		out = append(out, "Account admin: "+strings.Join(accts, ", "))
	}
	if len(setups) > 0 {
		out = append(out, "Setup: "+strings.Join(setups, ", "))
	}
	if len(out) == 0 && pg.HasMe {
		return "Bedrock user"
	}
	return strings.Join(out, " · ")
}

// ShowGroups is whether the admin has the Groups page: global and group admins.
func (pg page) ShowGroups() bool { return pg.Global || len(pg.Groups) > 0 }

// searchItem is one entry of the top bar's search: its kind, what it's called, a detail line,
// and the page it opens.
type searchItem struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Sub   string `json:"sub,omitempty"`
	Href  string `json:"href"`
}

// searchIndex lists the setups, accounts, users and models of the admin's scope (installed setups
// only; users from the setups' latest reports; models with spend this month or last).
func searchIndex(v *data.View, names map[string]string, now time.Time) []searchItem {
	var setups, accounts, users []searchItem
	count := map[string]int{}
	for _, r := range v.Reports {
		if r.Status != fleet.StatusActive {
			continue
		}
		count[r.Account]++
		acct := r.Account
		if n := names[r.Account]; n != "" {
			acct = n + " (" + r.Account + ")"
		}
		sub := "Account " + acct
		if r.Display() != r.ID {
			sub = r.ID + " · " + sub
		}
		if gs := groupsOf(v.Groups, r.Account, r.ID); len(gs) > 0 {
			sub += " · " + strings.Join(gs, ", ")
		}
		setups = append(setups, searchItem{"Setup", r.Display(), sub, "/setups/" + url.PathEscape(r.Account) + "/" + url.PathEscape(r.ID)})
		seen := map[string]bool{}
		for _, p := range r.People {
			if p.Email == "" || seen[p.Email] {
				continue
			}
			seen[p.Email] = true
			q := url.Values{"account": {r.Account}, "id": {r.ID}}
			users = append(users, searchItem{"User", p.Email, r.Account + "/" + r.Display(), "/users?" + q.Encode() + "#find=" + url.QueryEscape(p.Email)})
		}
	}
	for a, n := range count {
		label, sub := a, fmt.Sprintf("%d %s", n, map[bool]string{true: "setup", false: "setups"}[n == 1])
		if name := names[a]; name != "" {
			label, sub = name, a+" · "+sub
		}
		accounts = append(accounts, searchItem{"Account", label, sub, "/setups?account=" + url.QueryEscape(a)})
	}
	reports := slices.DeleteFunc(slices.Clone(v.Reports), func(r fleet.Report) bool { return r.Status != fleet.StatusActive })
	cur := now.UTC().Format("2006-01")
	models := map[string]bool{}
	for _, m := range []string{cur, prevMonth(cur)} {
		for _, s := range fleet.UsageByModel(usageOf(v.Usage[m], reports), "") {
			models[s.Key] = true
		}
	}
	var out []searchItem
	byLabel := func(a, b searchItem) int { return cmp.Or(cmp.Compare(a.Label, b.Label), cmp.Compare(a.Sub, b.Sub)) }
	for _, list := range [][]searchItem{setups, accounts, users} {
		slices.SortFunc(list, byLabel)
		out = append(out, list...)
	}
	for _, m := range slices.Sorted(maps.Keys(models)) {
		out = append(out, searchItem{"Model", m, "Spend this month or last", "/models#find=" + url.QueryEscape(m)})
	}
	return out
}

// searchAPI serves the search index of the caller's scope, for the top bar's Search.
func (s *Server) searchAPI(w http.ResponseWriter, r *http.Request) {
	_, v, ok := s.sessionFor(w, r, true)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, map[string]any{"items": searchIndex(v, s.names(), s.Now())})
}
