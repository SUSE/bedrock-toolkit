package web

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Shared filters stay with a person across pages: they live in the URL (?month=, ?compare=,
// ?group=, ?account=, ?id=, ?product=, ?call_region=), and every link to another page of the app
// carries the ones that target page supports. Page-local controls (sort, dir, months, status,
// reporting) stay with their page. Nothing is stored in a cookie or session: a fresh visit starts
// with defaults, and links stay shareable.

// sharedFilterKeys is the canonical order of shared filters carried across pages.
var sharedFilterKeys = []string{"month", "compare", "group", "account", "id", "product", "call_region"}

// filterChip is one active shared filter shown in the page's active-filter bar.
type filterChip struct {
	Label string
	Value string
	// ClearHref links to the current page with this one filter removed.
	ClearHref string
}

// pageFilterKeys returns the shared filter keys that the target path supports.
func pageFilterKeys(path string) []string {
	switch {
	case path == "" || path == "/":
		return []string{"month", "compare", "group", "account", "id", "product", "call_region"}
	case path == "/setups":
		return []string{"month", "group", "account", "id"}
	case path == "/users":
		return []string{"month", "group", "account", "id", "product"}
	case path == "/products" || path == "/spend" || path == "/days" || path == "/months":
		return []string{"month", "group", "account", "id", "product", "call_region"}
	case path == "/regions" || path == "/models":
		return []string{"month", "group", "account", "id", "product"}
	case strings.HasPrefix(path, "/setups/"):
		return []string{"month", "compare"}
	case path == "/groups":
		return nil
	case path == "/me" || path == "/profile" || path == "/access" || path == "/audit":
		return []string{"month"}
	default:
		return []string{"month"}
	}
}

// carriedMonth is the month of the request's URL when it is one the app can show; "" when the
// request has none or an invalid one, which the pages drop.
func carriedMonth(u *url.URL, now time.Time) string {
	m := u.Query().Get("month")
	if m == "" || checkMonth("month", m, now.UTC().Format("2006-01")) != nil {
		return ""
	}
	return m
}

// carriedFilters extracts the active shared filters from the request URL and effective page state.
func carriedFilters(u *url.URL, pg *page, now time.Time) url.Values {
	out := url.Values{}
	if pg.Carry != "" {
		out.Set("month", pg.Carry)
	}
	cur := now.UTC().Format("2006-01")
	if pg.Dash != nil {
		q := pg.Dash.Query
		if !q.CompareAuto {
			if len(q.Compare) == 0 && slices.Contains(list(u.Query(), "compare"), "none") {
				out.Set("compare", "none")
			} else if len(q.Compare) > 0 {
				out.Set("compare", strings.Join(q.Compare, ","))
			}
		}
		if q.Group != "" {
			out.Set("group", q.Group)
		}
		if len(q.Accounts) > 0 {
			out.Set("account", strings.Join(q.Accounts, ","))
		}
		if len(q.IDs) > 0 {
			out.Set("id", strings.Join(q.IDs, ","))
		}
		if q.Product != "" {
			out.Set("product", q.Product)
		}
		if q.CallRegion != "" {
			out.Set("call_region", q.CallRegion)
		}
		return out
	}
	if pg.Setup != nil {
		// Setup detail page: carry month (above) and explicit compare if valid.
		if c := u.Query().Get("compare"); c != "" {
			if c == "none" || checkMonth("compare", c, cur) == nil {
				out.Set("compare", c)
			}
		}
		return out
	}
	// Report pages: read from pg.Q (already validated/resolved), but don't carry an
	// auto-selected single account on /users if the user didn't pick it in the URL.
	if pg.View != "" && pg.View != "group" {
		q := pg.Q
		if q.Group != "" {
			out.Set("group", q.Group)
		}
		if len(q.Accounts) > 0 && u.Query().Get("account") != "" {
			out.Set("account", strings.Join(q.Accounts, ","))
		}
		if len(q.IDs) > 0 {
			out.Set("id", strings.Join(q.IDs, ","))
		}
		if q.Product != "" {
			out.Set("product", q.Product)
		}
		if q.CallRegion != "" {
			out.Set("call_region", q.CallRegion)
		}
	}
	return out
}

// buildFilterChips constructs the visible active-filter chips and a one-click Clear filters link
// when any scope filter is active (or a non-current month is carried on a page without a Month
// picker).
func buildFilterChips(u *url.URL, carried url.Values, hasMonthPicker bool, names, idDisplay map[string]string, now time.Time) ([]filterChip, string) {
	cur := now.UTC().Format("2006-01")
	hasScope := carried.Get("group") != "" || carried.Get("account") != "" || carried.Get("id") != "" ||
		carried.Get("product") != "" || carried.Get("call_region") != ""
	nonCurMonth := carried.Get("month") != "" && carried.Get("month") != cur
	if !hasScope && (!nonCurMonth || hasMonthPicker) {
		return nil, ""
	}
	drop := func(key string) string {
		q := u.Query()
		q.Del(key)
		if len(q) == 0 {
			return u.Path
		}
		return u.Path + "?" + q.Encode()
	}
	var chips []filterChip
	if v := carried.Get("group"); v != "" {
		chips = append(chips, filterChip{Label: "Group", Value: v, ClearHref: drop("group")})
	}
	if v := carried.Get("account"); v != "" {
		var parts []string
		for _, a := range strings.Split(v, ",") {
			parts = append(parts, accountLabel(names, a))
		}
		chips = append(chips, filterChip{Label: "Account", Value: strings.Join(parts, ", "), ClearHref: drop("account")})
	}
	if v := carried.Get("id"); v != "" {
		var parts []string
		for _, id := range strings.Split(v, ",") {
			if d := idDisplay[id]; d != "" {
				parts = append(parts, d)
			} else {
				parts = append(parts, id)
			}
		}
		chips = append(chips, filterChip{Label: "Setup", Value: strings.Join(parts, ", "), ClearHref: drop("id")})
	}
	if v := carried.Get("product"); v != "" {
		chips = append(chips, filterChip{Label: "Product", Value: v, ClearHref: drop("product")})
	}
	if v := carried.Get("call_region"); v != "" {
		chips = append(chips, filterChip{Label: "Called from", Value: v, ClearHref: drop("call_region")})
	}
	if nonCurMonth {
		chips = append(chips, filterChip{Label: "Month", Value: shortMonth(carried.Get("month")), ClearHref: drop("month")})
	}
	// Clear filters resets all shared filters (including month and compare) while preserving
	// page-local controls like by=month on /spend.
	q := u.Query()
	for _, k := range sharedFilterKeys {
		q.Del(k)
	}
	clearHref := u.Path
	if len(q) > 0 {
		clearHref += "?" + q.Encode()
	}
	return chips, clearHref
}

// backToCurrent links to the request's page without its month, when the month isn't the current
// one: the page then shows the current month (or the month before, if it has no usage yet).
func backToCurrent(u *url.URL, month string, now time.Time) string {
	if month == "" || month == now.UTC().Format("2006-01") {
		return ""
	}
	q := u.Query()
	q.Del("month")
	if len(q) == 0 {
		return u.Path
	}
	return u.Path + "?" + q.Encode()
}

// hrefRE matches a link to the app's own pages: a path, or a query of the page itself.
// Links marked data-month="reset" drop month; links marked data-filters="reset" drop all shared
// filters (used by "Clear filters" and individual chip remove links).
var hrefRE = regexp.MustCompile(`(data-(?:month|filters)="reset" )?href="([/?][^"]*)"`)

// carryMonth adds month m to the links of a rendered page that set none.
func carryMonth(page []byte, m string) []byte {
	if m == "" {
		return page
	}
	return carryFilters(page, url.Values{"month": {m}})
}

// carryFilters adds the carried shared filters to every internal link of a rendered page that
// supports them and does not already set them.
func carryFilters(page []byte, carried url.Values) []byte {
	if len(carried) == 0 {
		return page
	}
	return hrefRE.ReplaceAllFunc(page, func(b []byte) []byte {
		sub := hrefRE.FindSubmatch(b)
		marker := string(sub[1])
		href := string(sub[2])
		if marker == `data-filters="reset" ` {
			return b
		}
		if marker == `data-month="reset" ` {
			// Preserve all carried filters except month.
			f := url.Values{}
			for k, v := range carried {
				if k != "month" {
					f[k] = v
				}
			}
			return []byte(marker + `href="` + withFilters(href, f) + `"`)
		}
		return []byte(`href="` + withFilters(href, carried) + `"`)
	})
}

// noMonth are the paths that are not pages of reports: assets, sign-in and the API.
var noMonth = []string{"//", "/static/", "/api/", "/login", "/logout", "/signed-out", "/auth/", "/healthz", "/readyz"}

// withMonth is href, as HTML (& is &amp;), with month m unless it sets one or isn't a page.
func withMonth(href, m string) string {
	return withFilters(href, url.Values{"month": {m}})
}

// withFilters is href, as HTML (& is &amp;), with the carried shared filters that the target
// path supports, without overwriting any filter href already sets.
func withFilters(href string, carried url.Values) string {
	if len(carried) == 0 {
		return href
	}
	for _, p := range noMonth {
		if strings.HasPrefix(href, p) {
			return href
		}
	}
	link, frag, hasFrag := strings.Cut(href, "#")
	path, query, _ := strings.Cut(link, "?")
	allowed := pageFilterKeys(path)
	if len(allowed) == 0 {
		return href
	}
	vals, err := url.ParseQuery(strings.ReplaceAll(query, "&amp;", "&"))
	if err != nil {
		return href
	}
	var extra []string
	for _, k := range allowed {
		v := carried.Get(k)
		if v == "" || vals.Has(k) {
			continue
		}
		extra = append(extra, k+"="+url.QueryEscape(v))
	}
	if len(extra) == 0 {
		return href
	}
	out := path + "?"
	if query != "" {
		out += query + "&amp;"
	}
	out += strings.Join(extra, "&amp;")
	if hasFrag {
		out += "#" + frag
	}
	return out
}
