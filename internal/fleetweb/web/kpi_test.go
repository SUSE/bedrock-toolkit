package web

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
)

// kpiApp has a paused user in a1 (team-a), a user near the limit in b1 (team-b), a user under it
// in a1, and b1 stale.
func kpiApp(t *testing.T) *app {
	t.Helper()
	a := newApp(t)
	snap := snapshot()
	a1, b1 := &snap.Reports[0], &snap.Reports[1]
	a1.People = append(a1.People, fleet.Person{Email: "paused@example.com", Kind: "sso", Product: "rancher", SetUp: true, Paused: true, SpendUSD: 50, LimitUSD: 50},
		fleet.Person{Email: "low@example.com", Kind: "sso", Product: "rancher", SetUp: true, SpendUSD: 1, LimitUSD: 50})
	a1.Users.Paused, a1.Users.NearLimit = 1, 1
	b1.People = append(b1.People, fleet.Person{Email: "near@example.com", Kind: "sso", Product: "rancher", SetUp: true, SpendUSD: 45, LimitUSD: 50})
	b1.Users.NearLimit = 1
	b1.ReportedAt = now.Add(-48 * time.Hour)
	a.data.snap = snap
	return a
}

func TestUsersByStatus(t *testing.T) {
	a := kpiApp(t)
	for _, c := range []struct {
		groups    []string
		query     string
		want, not []string
	}{
		{[]string{"idp-admins"}, "status=paused,near", []string{"paused@example.com", "near@example.com"}, []string{"low@example.com", "achen@"}},
		{[]string{"idp-admins"}, "status=paused", []string{"paused@example.com"}, []string{"near@example.com"}},
		{[]string{"idp-admins"}, "status=active", []string{"paused@example.com", "near@example.com", "low@example.com"}, []string{"achen@"}},
		{[]string{"idp-team-a"}, "status=paused,near", []string{"paused@example.com"}, []string{"near@example.com"}},
		{[]string{"idp-admins"}, "status=paused,near&sort=limit-used&dir=desc", []string{"paused@example.com"}, nil},
	} {
		code, page, _ := a.get(t, "/users?"+c.query, signIn(t, c.groups...))
		body := mainTable(page)
		if code != http.StatusOK {
			t.Fatalf("%s: %d", c.query, code)
		}
		for _, w := range c.want {
			if !strings.Contains(body, w) {
				t.Errorf("%v %s: no %s:\n%s", c.groups, c.query, w, body)
			}
		}
		for _, n := range c.not {
			if strings.Contains(body, n) {
				t.Errorf("%v %s: has %s", c.groups, c.query, n)
			}
		}
	}
	c := signIn(t, "idp-admins")
	_, page, _ := a.get(t, "/users?status=paused,near&sort=limit-used&dir=desc", c)
	if body := mainTable(page); strings.Index(body, "paused@") > strings.Index(body, "near@") {
		t.Errorf("limit-used desc: near before paused:\n%s", body)
	}
	if !strings.Contains(page, `<option value="paused,near" selected>`) {
		t.Errorf("status select:\n%s", page)
	}
	for _, q := range []string{"status=gone", "reporting=fresh"} {
		if code, _, _ := a.get(t, "/users?"+q, c); code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, code)
		}
	}
}

func TestStaleSetups(t *testing.T) {
	a := kpiApp(t)
	_, page, _ := a.get(t, "/setups?reporting=stale", signIn(t, "idp-admins"))
	if body := mainTable(page); strings.Contains(body, ">a1<") || !strings.Contains(body, ">b1<") {
		t.Fatalf("stale:\n%s", body)
	}
	_, page, _ = a.get(t, "/setups?reporting=stale", signIn(t, "idp-team-a"))
	if body := mainTable(page); strings.Contains(body, ">b1<") || !strings.Contains(page, "No stale setups") {
		t.Fatalf("group admin stale:\n%s", body)
	}
}

func TestDashboardCardLinks(t *testing.T) {
	a := kpiApp(t)
	_, page, _ := a.get(t, "/?group=team-b&product=rancher", signIn(t, "idp-admins"))
	for _, w := range []string{
		`href="/setups?group=team-b&amp;sort=spend" aria-label="View setups by spend"`,
		`href="/setups?group=team-b&amp;sort=forecast"`,
		`href="/users?group=team-b&amp;product=rancher&amp;status=active" aria-label="View active users"`,
		`href="/setups?dir=asc&amp;group=team-b&amp;sort=reported"`,
		`href="/setups?group=team-b&amp;reporting=stale"`,
		`href="/users?dir=desc&amp;group=team-b&amp;product=rancher&amp;sort=limit-used&amp;status=paused%2Cnear"`,
		"80% of their own monthly limit",
	} {
		if !strings.Contains(page, w) {
			t.Errorf("no %s", w)
		}
	}
	_, page, _ = a.get(t, "/?month=2026-04", signIn(t, "idp-admins"))
	if !strings.Contains(page, `href="/spend?by=day&amp;month=2026-04"`) || strings.Contains(page, `class="cardlink" href="/users`) || strings.Contains(page, `class="cardlink" href="/setups`) {
		t.Errorf("past month links:\n%s", page)
	}
}

func TestNearBreakdown(t *testing.T) {
	rep := func(id string, near int) fleet.Report {
		return fleet.Report{Account: "111122223333", ID: id, Status: fleet.StatusActive, Users: fleet.Counts{NearLimit: near}}
	}
	reports := []fleet.Report{rep("a", 2), rep("b", 1), rep("c", 3), rep("d", 1), rep("e", 0)}
	got, more := nearBreakdown(reports, nil, "")
	if len(got) != 3 || got[0] != (nearCount{"c", 3}) || got[1] != (nearCount{"a", 2}) || got[2] != (nearCount{"b", 1}) || more != 1 {
		t.Errorf("by setup: %v +%d", got, more)
	}
	groups := []fleet.Group{{Name: "team-a", Members: []string{"111122223333/a", "111122223333/b"}}}
	got, more = nearBreakdown(reports, groups, "")
	if len(got) != 2 || got[0] != (nearCount{"no group", 4}) || got[1] != (nearCount{"team-a", 3}) || more != 0 {
		t.Errorf("by group: %v +%d", got, more)
	}
}
