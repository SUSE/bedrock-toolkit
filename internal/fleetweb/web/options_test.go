package web

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
)

func values(p picker) (out []string) {
	for _, o := range p.Options {
		if !o.Hidden {
			out = append(out, o.Value)
		}
	}
	return out
}

func TestPickers(t *testing.T) {
	snap := snapshot()
	names := map[string]string{"111122223333": "Production"}
	all := snap.For(data.Access{Global: true})
	acc, id, prod, _ := pickers(all, query{}, names)
	if got := values(acc); !slices.Equal(got, []string{"111122223333", "444455556666"}) || acc.Options[0].Label != "Production (111122223333)" {
		t.Errorf("accounts: %v %+v", got, acc.Options)
	}
	if got := values(id); !slices.Equal(got, []string{"a1", "b1"}) || id.Options[0].Accounts != "111122223333" {
		t.Errorf("ids: %+v", id.Options)
	}
	if got := values(prod); !slices.Equal(got, []string{"rancher"}) || acc.Datalist {
		t.Errorf("products: %v", got)
	}
	// The IDs follow the chosen account; a chosen ID stays shown even if it doesn't match.
	if _, id, _, _ := pickers(all, query{Accounts: []string{"444455556666"}}, names); !slices.Equal(values(id), []string{"b1"}) {
		t.Errorf("ids of 444455556666: %v", values(id))
	}
	if _, id, _, _ := pickers(all, query{Accounts: []string{"444455556666"}, IDs: []string{"a1"}}, names); !slices.Equal(values(id), []string{"a1", "b1"}) {
		t.Errorf("chosen id: %v", values(id))
	}
	// A group admin is offered only their group's accounts, IDs and products.
	team := snap.For(data.Access{Groups: []string{"team-a"}})
	if acc, id, _, _ := pickers(team, query{}, names); !slices.Equal(values(acc), []string{"111122223333"}) || !slices.Equal(values(id), []string{"a1"}) {
		t.Errorf("group admin: %v %v", values(acc), values(id))
	}
	// A URL value that isn't offered stays, so the form sends it back and the page shows its error.
	if acc, _, _, _ := pickers(team, query{Accounts: []string{"444455556666", "1"}}, names); acc.Options[len(acc.Options)-1].Value != "444455556666,1" {
		t.Errorf("kept: %+v", acc.Options)
	}
	for range datalistOver {
		snap.Reports = append(snap.Reports, snap.Reports[0])
		snap.Reports[len(snap.Reports)-1].Account = strings.Repeat("1", 11) + string(rune('a'+len(snap.Reports)%26)) + string(rune('a'+len(snap.Reports)/26))
	}
	if acc, _, _, _ := pickers(snap.For(data.Access{Global: true}), query{}, nil); !acc.Datalist {
		t.Errorf("long lists use a datalist: %d", len(acc.Options))
	}
}

func TestDataMonths(t *testing.T) {
	v := snapshot().For(data.Access{Global: true})
	if got := dataMonths(v, "2026-07"); !slices.Equal(got, []string{"2026-07", "2026-05", "2026-04"}) {
		t.Errorf("months: %v", got)
	}
	team := snapshot().For(data.Access{Groups: []string{"team-b"}}) // b1 has no April usage
	if got := dataMonths(team, "2026-05"); !slices.Equal(got, []string{"2026-05"}) {
		t.Errorf("group months: %v", got)
	}
	if got := monthCounts(4); !slices.Equal(got, []int{1, 2, 3, 4, 6, 12, data.Months}) {
		t.Errorf("counts: %v", got)
	}
}

var (
	monthSelectRE = regexp.MustCompile(`(?s)<select id="f-month" name="month">(.*?)</select>`)
	optValRE      = regexp.MustCompile(`<option value="([^"]+)"`)
)

func pickerMonths(t *testing.T, body string) []string {
	t.Helper()
	m := monthSelectRE.FindStringSubmatch(body)
	if len(m) < 2 {
		t.Fatalf("no #f-month select in page")
	}
	var out []string
	for _, o := range optValRE.FindAllStringSubmatch(m[1], -1) {
		out = append(out, o[1])
	}
	return out
}

func TestMonthPickerConsistentAcrossPages(t *testing.T) {
	a := newApp(t)
	cases := []struct {
		name  string
		role  string
		pages []string
		want  []string
	}{
		{
			name:  "global",
			role:  "idp-admins",
			pages: []string{"/", "/products", "/regions", "/models", "/spend", "/spend?by=month", "/setups/111122223333/a1"},
			want:  []string{"2026-05", "2026-04"},
		},
		{
			name:  "group-with-two-months",
			role:  "idp-team-a",
			pages: []string{"/", "/products", "/regions", "/models", "/spend", "/setups/111122223333/a1"},
			want:  []string{"2026-05", "2026-04"},
		},
		{
			name:  "group-with-one-month",
			role:  "idp-team-b",
			pages: []string{"/", "/products", "/regions", "/models", "/spend", "/setups/444455556666/b1"},
			want:  []string{"2026-05"},
		},
		{
			name:  "account-admin",
			role:  "idp-acct-b",
			pages: []string{"/", "/products", "/regions", "/models", "/spend", "/setups/444455556666/b1"},
			want:  []string{"2026-05"},
		},
	}
	for _, tc := range cases {
		c := signIn(t, tc.role)
		for _, path := range tc.pages {
			code, body, _ := a.get(t, path, c)
			if code != 200 {
				t.Fatalf("%s %s: status %d", tc.name, path, code)
			}
			if got := pickerMonths(t, body); !slices.Equal(got, tc.want) {
				t.Errorf("%s %s: picker months = %v, want %v", tc.name, path, got, tc.want)
			}
		}
	}

	// Requesting a valid month with no data falls back to the newest available month with a notice
	// and does not add the empty month to the picker or carry it in links.
	c := signIn(t, "idp-admins")
	for _, path := range []string{"/?month=2026-01", "/products?month=2026-01", "/regions?month=2026-01",
		"/models?month=2026-01", "/spend?month=2026-01", "/setups/111122223333/a1?month=2026-01"} {
		code, body, _ := a.get(t, path, c)
		if code != 200 {
			t.Fatalf("%s: status %d", path, code)
		}
		if !strings.Contains(body, "No data for January 2026, so this is May 2026.") {
			t.Errorf("%s: missing fallback notice", path)
		}
		if got := pickerMonths(t, body); !slices.Equal(got, []string{"2026-05", "2026-04"}) {
			t.Errorf("%s: picker = %v, want [2026-05 2026-04]", path, got)
		}
		if strings.Contains(body, `href="/products?month=2026-01"`) || strings.Contains(body, `<meta name="fleet-month" content="2026-01">`) {
			t.Errorf("%s: carried unavailable month in links", path)
		}
	}
	// My usage falls back the same way for a month without the user's data.
	meCode, meBody, _ := a.get(t, "/me?month=2026-01", signIn(t, "bedrock-user-b1-bsmith"))
	if meCode != 200 || !strings.Contains(meBody, "No data for January 2026, so this is May 2026.") ||
		!slices.Equal(pickerMonths(t, meBody), []string{"2026-05"}) {
		t.Errorf("/me?month=2026-01: code=%d picker=%v", meCode, pickerMonths(t, meBody))
	}

	// On the 1st of a new month before it has data, the current month stays in the picker (so
	// carry-over / "Show June 2026" still works), and an empty older month falls back to May 2026.
	a2 := newApp(t, func(s *Server) {
		s.Now = func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }
	})
	for _, path := range []string{"/", "/products", "/setups/111122223333/a1"} {
		_, body, _ := a2.get(t, path, c)
		if got := pickerMonths(t, body); !slices.Equal(got, []string{"2026-06", "2026-05", "2026-04"}) {
			t.Errorf("June 1 %s: picker = %v", path, got)
		}
		_, fbBody, _ := a2.get(t, path+"?month=2026-01", c)
		if !strings.Contains(fbBody, "No data for January 2026, so this is May 2026.") {
			t.Errorf("June 1 %s?month=2026-01: missing fallback to May 2026", path)
		}
	}
}

func TestUsersPickTheOnlyAccount(t *testing.T) {
	a := newApp(t)
	if _, body, _ := a.get(t, "/users", signIn(t, "idp-team-a")); !strings.Contains(body, "achen@example.com") || strings.Contains(body, "bsmith") {
		t.Errorf("one account in scope is shown without asking:\n%s", body)
	}
	_, body, _ := a.get(t, "/users", signIn(t, "idp-admins"))
	if !strings.Contains(body, `<option value="">All</option>`) || !strings.Contains(body, "achen@example.com") || !strings.Contains(body, "bsmith@example.com") || strings.Contains(body, "Pick an account") {
		t.Errorf("several accounts: list every in-scope user by default:\n%s", body)
	}
	if _, body, _ := a.get(t, "/products", signIn(t, "idp-admins")); !strings.Contains(body, `<option value="">All</option>`) ||
		!strings.Contains(body, `<select id="f-month" name="month">`) {
		t.Errorf("products page pickers:\n%s", body)
	}
}
