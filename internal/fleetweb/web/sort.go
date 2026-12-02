package web

import (
	"cmp"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A report page's main table sorts on the server, by sort=<column> and dir=asc|desc, so the
// order is in the URL: the filters, the CSV export and a bookmark keep it, and it works
// without JavaScript. The setups view's CLI keys (spend, forecast, set-up, onboarded) are
// column keys too.

var (
	sortKeyRE = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	numberRE  = regexp.MustCompile(`\d[\d,]*(\.\d+)?`)
	slugRE    = regexp.MustCompile(`[^a-z0-9]+`)
)

// colKey is a column's name in sort=: its header in lower case with dashes, without units.
func colKey(header string) string {
	h := strings.ToLower(strings.TrimSpace(header))
	if strings.HasPrefix(h, "vs ") {
		return "vs"
	}
	h, _, _ = strings.Cut(h, "(")
	h = strings.TrimSuffix(strings.TrimSpace(h), " called from")
	return strings.Trim(slugRE.ReplaceAllString(h, "-"), "-")
}

// sortValue is what a cell sorts by: a number for numeric cells (the first number in the text,
// so 12/40 sorts by 12 and ▼ 5% by -5), its text otherwise. Missing is a dash or nothing.
func sortValue(c cell) (n float64, s string, numeric, missing bool) {
	if c.SortNum != nil {
		return *c.SortNum, "", true, false
	}
	t := strings.TrimSpace(c.Text)
	if t == "" || t == "-" || t == "—" {
		return 0, "", false, true
	}
	if c.Numeric {
		if m := numberRE.FindString(t); m != "" {
			if v, err := strconv.ParseFloat(strings.ReplaceAll(m, ",", ""), 64); err == nil {
				if strings.HasPrefix(t, "-") || strings.HasPrefix(t, "▼") {
					v = -v
				}
				return v, "", true, false
			}
		}
	}
	return 0, strings.ToLower(t + "\x00" + c.Sub), false, false
}

// sortColumn is a sortable column header: its key, and the link that sorts by it.
type sortColumn struct {
	Text string
	Key  string
	Href string
	// Sort is the aria-sort value of the column the table is sorted by.
	Sort    string
	Numeric bool
}

// sortTable sorts the main table, and the CSV rows with it, by q.Sort and q.Dir. Numbers sort
// largest first and text A to Z unless dir says otherwise; missing values go last either way;
// ties keep the view's own order. An unknown column is an error.
func sortTable(res *result, q query) error {
	if len(res.Tables) == 0 {
		return nil
	}
	t := &res.Tables[0]
	col := -1
	var keys []string
	for i, h := range t.Header {
		if k := colKey(h); k != "" {
			keys = append(keys, k)
			if k == q.Sort {
				col = i
			}
		}
	}
	timeTable := len(t.Header) > 0 && (t.Header[0] == "Date" || t.Header[0] == "Month")
	if q.Sort == "" {
		if !timeTable {
			return nil
		}
		// Time tables list the newest first unless sorted otherwise.
		col, q.Dir = 0, "desc"
	}
	if col < 0 {
		return fmt.Errorf("sort: no column %q here; use one of %s", q.Sort, strings.Join(keys, ", "))
	}
	numeric := false
	for _, r := range t.Rows {
		if _, _, num, missing := sortValue(r[col]); !missing {
			numeric = num
			break
		}
	}
	desc := q.Dir == "desc" || (q.Dir == "" && numeric)
	idx := make([]int, len(t.Rows))
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int {
		an, as, _, am := sortValue(t.Rows[a][col])
		bn, bs, _, bm := sortValue(t.Rows[b][col])
		if am || bm {
			return map[bool]int{true: 1, false: 0}[am] - map[bool]int{true: 1, false: 0}[bm]
		}
		c := cmp.Compare(an, bn)
		if c == 0 {
			c = cmp.Compare(as, bs)
		}
		if desc {
			return -c
		}
		return c
	})
	rows := make([][]cell, len(idx))
	for i, j := range idx {
		rows[i] = t.Rows[j]
	}
	t.Rows = rows
	if len(res.CSVRows) == len(idx) {
		csv := make([][]string, len(idx))
		for i, j := range idx {
			csv[i] = res.CSVRows[j]
		}
		res.CSVRows = csv
	}
	t.sorted, t.desc = col+1, desc
	return nil
}

// columns are the main table's headers as sort links on the page at path: the sorted column's
// link flips the direction; the others start from their default.
func (t table) columns(path string, q query) []sortColumn {
	out := make([]sortColumn, len(t.Header))
	for i, h := range t.Header {
		numeric := len(t.Rows) > 0 && i < len(t.Rows[0]) && t.Rows[0][i].Numeric
		out[i] = sortColumn{Text: h, Key: colKey(h), Numeric: numeric}
		if out[i].Key == "" {
			continue
		}
		v := q.values()
		if path != "/spend" {
			v.Del("by")
		}
		v.Set("sort", out[i].Key)
		v.Del("dir")
		if i+1 == t.sorted {
			out[i].Sort = map[bool]string{true: "descending", false: "ascending"}[t.desc]
			v.Set("dir", map[bool]string{true: "asc", false: "desc"}[t.desc])
		}
		out[i].Href = path + "?" + v.Encode()
	}
	return out
}

// checkSort checks the sort and dir parameters' form; sortTable checks the column.
func checkSort(q url.Values) error {
	if s := q.Get("sort"); s != "" && !sortKeyRE.MatchString(s) {
		return fmt.Errorf("sort: %q is not a column name", s)
	}
	if d := q.Get("dir"); d != "" && d != "asc" && d != "desc" {
		return fmt.Errorf("dir: use asc or desc, not %q", d)
	}
	return nil
}

// SortColumns are the main table's headers as sort links.
func (pg page) SortColumns() []sortColumn {
	if pg.Result.Tables == nil {
		return nil
	}
	return pg.Result.Tables[0].columns(viewPath(pg.View), pg.Q)
}
