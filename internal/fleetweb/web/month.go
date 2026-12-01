package web

import (
	"net/url"
	"regexp"
	"strings"
	"time"
)

// The month a person picks stays with them across pages: it lives in the URL (?month=YYYY-MM),
// and every link of a page to the app's pages carries it, so that the next page shows the same
// month. Pages without a month view only pass it on. Nothing is stored: a fresh visit shows the
// current month. Only the month carries; the other filters stay with their page.

// carriedMonth is the month of the request's URL when it is one the app can show; "" when the
// request has none or an invalid one, which the pages drop.
func carriedMonth(u *url.URL, now time.Time) string {
	m := u.Query().Get("month")
	if m == "" || checkMonth("month", m, now.UTC().Format("2006-01")) != nil {
		return ""
	}
	return m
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

// hrefRE matches a link to the app's own pages: a path, or a query of the page itself. A link
// marked data-month="reset" keeps no month: Back to current month.
var hrefRE = regexp.MustCompile(`(data-month="reset" )?href="([/?][^"]*)"`)

// carryMonth adds month m to the links of a rendered page that set none.
func carryMonth(page []byte, m string) []byte {
	if m == "" {
		return page
	}
	return hrefRE.ReplaceAllFunc(page, func(b []byte) []byte {
		sub := hrefRE.FindSubmatch(b)
		if len(sub[1]) > 0 {
			return b
		}
		return []byte(`href="` + withMonth(string(sub[2]), m) + `"`)
	})
}

// noMonth are the paths that are not pages of reports: assets, sign-in and the API.
var noMonth = []string{"//", "/static/", "/api/", "/login", "/logout", "/signed-out", "/auth/", "/healthz", "/readyz"}

// withMonth is href, as HTML (& is &amp;), with month m unless it sets one or isn't a page.
func withMonth(href, m string) string {
	for _, p := range noMonth {
		if strings.HasPrefix(href, p) {
			return href
		}
	}
	link, frag, hasFrag := strings.Cut(href, "#")
	path, query, _ := strings.Cut(link, "?")
	if vals, err := url.ParseQuery(strings.ReplaceAll(query, "&amp;", "&")); err != nil || vals.Has("month") {
		return href
	}
	out := path + "?"
	if query != "" {
		out += query + "&amp;"
	}
	out += "month=" + url.QueryEscape(m)
	if hasFrag {
		out += "#" + frag
	}
	return out
}
