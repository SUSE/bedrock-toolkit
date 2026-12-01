package web

import (
	"slices"
	"strings"
	"testing"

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
	if got := dataMonths(v, "2026-07", ""); !slices.Equal(got, []string{"2026-07", "2026-05", "2026-04"}) {
		t.Errorf("months: %v", got)
	}
	team := snapshot().For(data.Access{Groups: []string{"team-b"}}) // b1 has no April usage
	if got := dataMonths(team, "2026-05", "2026-01"); !slices.Equal(got, []string{"2026-05", "2026-01"}) {
		t.Errorf("group months: %v", got)
	}
	if got := monthCounts(4); !slices.Equal(got, []int{1, 2, 3, 4, 6, 12, data.Months}) {
		t.Errorf("counts: %v", got)
	}
}

func TestUsersPickTheOnlyAccount(t *testing.T) {
	a := newApp(t)
	if _, body, _ := a.get(t, "/users", signIn(t, "idp-team-a")); !strings.Contains(body, "achen@example.com") || strings.Contains(body, "bsmith") {
		t.Errorf("one account in scope is shown without asking:\n%s", body)
	}
	_, body, _ := a.get(t, "/users", signIn(t, "idp-admins"))
	if !strings.Contains(body, `<option value="">Pick an account</option>`) || strings.Contains(body, "@example.com") || strings.Contains(body, `placeholder="111122223333"`) {
		t.Errorf("several accounts: pick one:\n%s", body)
	}
	if _, body, _ := a.get(t, "/products", signIn(t, "idp-admins")); !strings.Contains(body, `<option value="">All</option>`) ||
		!strings.Contains(body, `<select id="f-month" name="month">`) {
		t.Errorf("products page pickers:\n%s", body)
	}
}
