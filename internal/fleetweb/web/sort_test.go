package web

import (
	"strings"
	"testing"
)

func TestColKey(t *testing.T) {
	for h, want := range map[string]string{"Spend (USD)": "spend", "Set up": "set-up", "vs Oct": "vs", "Region called from": "region",
		"Setup": "setup", "": "", "Forecast": "forecast"} {
		if got := colKey(h); got != want {
			t.Errorf("colKey(%q) = %q, want %q", h, got, want)
		}
	}
}

func TestSortTable(t *testing.T) {
	when := func(v float64) cell { c := txt("ago"); c.SortNum = &v; return c }
	res := func() result {
		return result{Tables: []table{{Header: []string{"Name", "Active", "vs Oct", "Reported", ""}, Rows: [][]cell{
			{txt("beta"), {Text: "3/9", Numeric: true}, {Text: "▼ 5%", Numeric: true}, when(2), bar(1, 1)},
			{txt("alpha"), {Text: "12/40", Numeric: true}, {Text: "-", Numeric: true}, when(3), bar(1, 1)},
			{txt("Gamma"), {Text: "1,200/2,000", Numeric: true}, {Text: "▲ 7%", Numeric: true}, txt("-"), bar(1, 1)},
		}}}, CSVRows: [][]string{{"beta"}, {"alpha"}, {"Gamma"}}}
	}
	for _, tc := range []struct{ sort, dir, want string }{
		{"name", "", "alpha beta Gamma"}, // text: A to Z first
		{"name", "desc", "Gamma beta alpha"},
		{"active", "", "Gamma alpha beta"}, // numbers: largest first, by the first number
		{"active", "asc", "beta alpha Gamma"},
		{"vs", "", "Gamma beta alpha"},       // ▼ is negative; missing last
		{"vs", "asc", "beta Gamma alpha"},    // missing last either way
		{"reported", "", "alpha beta Gamma"}, // by time, newest first
		{"", "", "beta alpha Gamma"},         // no sort: the view's order
	} {
		r := res()
		if err := sortTable(&r, query{Sort: tc.sort, Dir: tc.dir}); err != nil {
			t.Fatal(err)
		}
		var got, csv []string
		for i, row := range r.Tables[0].Rows {
			got, csv = append(got, row[0].Text), append(csv, r.CSVRows[i][0])
		}
		if strings.Join(got, " ") != tc.want || strings.Join(csv, " ") != tc.want {
			t.Errorf("sort=%s dir=%s: rows %v, csv %v, want %s", tc.sort, tc.dir, got, csv, tc.want)
		}
	}
	r := res()
	if err := sortTable(&r, query{Sort: "spend"}); err == nil || !strings.Contains(err.Error(), "name, active, vs, reported") {
		t.Errorf("unknown column: %v", err)
	}
}

func TestSortedPages(t *testing.T) {
	a := newApp(t)
	c := signIn(t, "idp-admins")
	// The default setups order is by spend, b1 ($20) first; sorting by setup puts a1 first.
	order := func(body string) bool {
		body = mainTable(body)
		return strings.Index(body, ">a1<") < strings.Index(body, ">b1<")
	}
	if _, body, _ := a.get(t, "/setups", c); order(body) || !strings.Contains(body, `aria-sort="descending"><a class="sorter" href="/setups?dir=asc&amp;month=2026-05&amp;sort=spend"`) {
		t.Errorf("default order or spend link:\n%s", body)
	}
	_, body, _ := a.get(t, "/setups?sort=setup", c)
	if !order(body) || !strings.Contains(body, `aria-sort="ascending"><a class="sorter" href="/setups?dir=desc&amp;month=2026-05&amp;sort=setup"`) ||
		!strings.Contains(body, `<input type="hidden" name="sort" value="setup">`) {
		t.Errorf("sort=setup:\n%s", body)
	}
	if _, body, _ := a.get(t, "/setups?format=csv&sort=setup&dir=desc", c); strings.Index(body, ",b1,") > strings.Index(body, ",a1,") {
		t.Errorf("csv order:\n%s", body)
	}
	if _, body, _ := a.get(t, "/regions?sort=spend&dir=asc&month=2026-05", c); !strings.Contains(body, `<input type="hidden" name="sort" value="spend">`) ||
		!strings.Contains(body, `<input type="hidden" name="dir" value="asc">`) {
		t.Errorf("filters keep the sort:\n%s", body)
	}
	for _, path := range []string{"/setups?sort=nope", "/regions?sort=Spend", "/setups?dir=up", "/setups?sort=setup&format=csv&dir=x"} {
		if code, _, _ := a.get(t, path, c); code != 400 {
			t.Errorf("%s: %d", path, code)
		}
	}
	// A group admin's sorted view is still only their group.
	if _, body, _ := a.get(t, "/setups?sort=setup&dir=desc", signIn(t, "idp-team-a")); !strings.Contains(mainTable(body), ">a1<") || strings.Contains(mainTable(body), ">b1<") {
		t.Errorf("group admin:\n%s", body)
	}
}

// mainTable is the page from its first table on, without the filters.
func mainTable(body string) string {
	if i := strings.Index(body, `<table id="t0"`); i >= 0 {
		return body[i:]
	}
	return body
}
