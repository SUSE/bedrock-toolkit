package data

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
)

func objects() []store.Object {
	t0 := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)
	o := func(key, kind, body string) store.Object {
		return store.Object{Key: key, Kind: kind, Body: []byte(body), LastModified: t0}
	}
	return []store.Object{
		o("111122223333/a.json", store.KindReport, `{"account":"111122223333","id":"a","spend_usd":10}`),
		o("111122223333/b.json", store.KindReport, `{"account":"111122223333","id":"b","spend_usd":20,"people":[{"email":"alice@example.com","role":"bedrock-user-b-alice","set_up":true}]}`),
		o("444455556666/c.json", store.KindReport, `{"account":"444455556666","id":"c","spend_usd":30}`),
		o("777788889999/d.json", store.KindReport, `{"account":"777788889999","id":"d","spend_usd":40}`),
		o("111122223333/a/usage/2026-05.json", store.KindUsage, `{"account":"111122223333","id":"a","month":"2026-05"}`),
		o("444455556666/c/usage/2026-05.json", store.KindUsage, `{"account":"444455556666","id":"c","month":"2026-05"}`),
		o("777788889999/d/usage/2026-04.json", store.KindUsage, `{"account":"777788889999","id":"d","month":"2026-04"}`),
		// eng: a whole account; ops: one setup of it and another account's setup.
		o("_groups/eng.json", store.KindGroup, `{"name":"eng","members":["111122223333"],"readers":["arn:aws:iam::111122223333:role/eng","arn:aws:iam::444455556666:role/eu-admins"]}`),
		o("_groups/ops.json", store.KindGroup, `{"name":"ops","members":["111122223333/a","444455556666/c"],"readers":["arn:aws:iam::111122223333:role/ops","arn:aws:iam::111122223333:role/shared","arn:aws:iam::111122223333:role/setup-b","arn:aws:iam::444455556666:role/eu-ops"]}`),
		o("_groups/sec.json", store.KindGroup, `{"name":"sec","members":["777788889999/d"],"readers":["arn:aws:iam::111122223333:role/shared"]}`),
		o("_groups/bad.json", store.KindInvalid, `says it is group "x"`),
		// Account admins: of one setup of a two-setup account; of c's account (a glob); of an account with no setups.
		o("_accounts/111122223333.json", store.KindAccount, `{"account":"111122223333","setups":{"b":{"roles":["arn:aws:iam::111122223333:role/setup-b","arn:aws:iam::111122223333:role/both"]},"zz":{"roles":["arn:aws:iam::111122223333:role/both"]}}}`),
		o("_accounts/444455556666.json", store.KindAccount, `{"account":"444455556666","name":"eu","roles":["arn:aws:iam::444455556666:role/eu-*"]}`),
		o("_accounts/999900001111.json", store.KindAccount, `{"account":"999900001111","roles":["arn:aws:iam::999900001111:role/empty"]}`),
	}
}

// caller is a session of role, as acct/role.
func caller(t *testing.T, role string) fleet.Caller {
	t.Helper()
	acct, name, _ := strings.Cut(role, "/")
	c, err := fleet.ParseCaller("arn:aws:sts::" + acct + ":assumed-role/" + name + "/achen@example.com")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func keys(v *View) []string {
	var out []string
	for _, r := range v.Reports {
		out = append(out, fleet.Key(r.Account, r.ID))
	}
	return out
}

func groupNames(v *View) []string {
	var out []string
	for _, g := range v.Groups {
		out = append(out, g.Name)
	}
	return out
}

func usageKeys(v *View) []string {
	var out []string
	for m, us := range v.Usage {
		for k := range us {
			out = append(out, m+" "+k)
		}
	}
	slices.Sort(out)
	return out
}

func TestScope(t *testing.T) {
	s := Build(objects(), 7, time.Now())
	global := []string{"arn:aws:iam::123456789012:role/fleet-admins", "arn:aws:iam::444455556666:role/eu-root"}
	for _, c := range []struct {
		name     string
		role     string
		roles    string
		reports  []string
		groups   []string
		usage    []string
		problems int
	}{
		{"global", "123456789012/fleet-admins", "global",
			[]string{"111122223333/a.json", "111122223333/b.json", "444455556666/c.json", "777788889999/d.json"},
			[]string{"eng", "ops", "sec"},
			[]string{"2026-04 777788889999/d.json", "2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 1},
		{"one group (account)", "111122223333/eng", "group:eng",
			[]string{"111122223333/a.json", "111122223333/b.json"}, []string{"eng"},
			[]string{"2026-05 111122223333/a.json"}, 0},
		{"one group (setups)", "111122223333/ops", "group:ops",
			[]string{"111122223333/a.json", "444455556666/c.json"}, []string{"ops"},
			[]string{"2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"one role in two fleet groups", "111122223333/shared", "group:ops,sec",
			[]string{"111122223333/a.json", "444455556666/c.json", "777788889999/d.json"}, []string{"ops", "sec"},
			[]string{"2026-04 777788889999/d.json", "2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"account admin (a glob)", "444455556666/eu-dev", "account:444455556666",
			[]string{"444455556666/c.json"}, nil, []string{"2026-05 444455556666/c.json"}, 0},
		{"group and account admin: the union", "444455556666/eu-admins", "group:eng;account:444455556666",
			[]string{"111122223333/a.json", "111122223333/b.json", "444455556666/c.json"}, []string{"eng"},
			[]string{"2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"account admin, overlapping a group, each setup once", "444455556666/eu-ops", "group:ops;account:444455556666",
			[]string{"111122223333/a.json", "444455556666/c.json"}, []string{"ops"},
			[]string{"2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"setup admin: one setup, not its siblings", "111122223333/both-x", "none", nil, nil, nil, 0},
		{"setup admin of a setup without a report yet", "111122223333/both", "account:111122223333/b,111122223333/zz",
			[]string{"111122223333/b.json"}, nil, nil, 0},
		{"setup admin and group reader: the union", "111122223333/setup-b", "group:ops;account:111122223333/b",
			[]string{"111122223333/a.json", "111122223333/b.json", "444455556666/c.json"}, []string{"ops"},
			[]string{"2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"account admin of an account without setups", "999900001111/empty", "account:999900001111", nil, nil, nil, 0},
		{"global wins over account", "444455556666/eu-root", "global",
			[]string{"111122223333/a.json", "111122223333/b.json", "444455556666/c.json", "777788889999/d.json"},
			[]string{"eng", "ops", "sec"},
			[]string{"2026-04 777788889999/d.json", "2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 1},
		{"none", "111122223333/other", "none", nil, nil, nil, 0},
		{"a role of the mapping's name in another account", "777788889999/eng", "none", nil, nil, nil, 0},
		// A Bedrock user sees no admin page: their own usage is only on My usage.
		{"Bedrock user", "111122223333/bedrock-user-b-alice", "user:111122223333/b", nil, nil, nil, 0},
		{"personal role name in another account", "444455556666/bedrock-user-b-alice", "none", nil, nil, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := Resolve(caller(t, c.role), global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles)
			if a.Roles() != c.roles || a.Any() != (c.roles != "none") {
				t.Fatalf("access = %+v (%s)", a, a.Roles())
			}
			v := s.For(a)
			if got := keys(v); !slices.Equal(got, c.reports) {
				t.Errorf("reports = %v, want %v", got, c.reports)
			}
			if got := groupNames(v); !slices.Equal(got, c.groups) {
				t.Errorf("groups = %v, want %v", got, c.groups)
			}
			if got := usageKeys(v); !slices.Equal(got, c.usage) {
				t.Errorf("usage = %v, want %v", got, c.usage)
			}
			for _, m := range v.Accounts {
				if !a.Global && !slices.ContainsFunc(a.Accounts, func(t string) bool { return t == m.Account || strings.HasPrefix(t, m.Account+"/") }) {
					t.Errorf("sees the mapping of account %s", m.Account)
				}
				if !a.Global && (m.Roles != nil || m.Setups != nil) {
					t.Errorf("sees the roles or setups of account %s's admins: %+v", m.Account, m)
				}
			}
			if len(v.Problems) != c.problems {
				t.Errorf("problems = %v", v.Problems)
			}
		})
	}
}

func TestResolveFollowsCurrentMappings(t *testing.T) {
	s := Build(objects(), 1, time.Now())
	eng := caller(t, "111122223333/eng")
	if a := Resolve(eng, nil, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles); !slices.Equal(a.Groups, []string{"eng"}) {
		t.Fatalf("access = %+v", a)
	}
	// The role is removed from the group's readers: access ends at once.
	objs := objects()
	objs[7].Body = []byte(`{"name":"eng","members":["111122223333"],"readers":["arn:aws:iam::111122223333:role/other"]}`)
	s = Build(objs, 2, time.Now())
	if a := Resolve(eng, nil, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles); a.Any() {
		t.Fatalf("access = %+v", a)
	}
	// Likewise for an account's admins.
	objs[len(objs)-2].Body = []byte(`{"account":"444455556666","roles":["arn:aws:iam::444455556666:role/other"]}`)
	s = Build(objs, 3, time.Now())
	if a := Resolve(caller(t, "444455556666/eu-dev"), nil, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles); a.Any() {
		t.Fatalf("access = %+v", a)
	}
}

type fakeStore struct {
	gen   int64
	err   error
	loads int
}

func (f *fakeStore) Generation(context.Context) (int64, error) { return f.gen, f.err }

func (f *fakeStore) Load(context.Context, string) ([]store.Object, error) {
	f.loads++
	return objects(), f.err
}

func TestLoaderKeepsLastSnapshot(t *testing.T) {
	ctx := context.Background()
	f := &fakeStore{gen: 1}
	l := &Loader{Store: f}
	if l.Current() != nil {
		t.Fatal("snapshot before load")
	}
	if err := l.Load(ctx); err != nil || l.Current().Generation != 1 || len(l.Current().Reports) != 4 {
		t.Fatalf("load: %v", err)
	}
	if err := l.Load(ctx); err != nil || f.loads != 1 {
		t.Fatalf("same generation reloaded (%d loads, %v)", f.loads, err)
	}
	f.err = errors.New("connection refused")
	if err := l.Load(ctx); err == nil || l.Err() == nil || l.Current() == nil {
		t.Fatal("failed load dropped the snapshot or lost the error")
	}
	f.err, f.gen = nil, 2
	if err := l.Load(ctx); err != nil || l.Err() != nil || l.Current().Generation != 2 {
		t.Fatalf("recovery: %v", err)
	}
}

func TestBuildUsesTrackedSpend(t *testing.T) {
	t0 := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	o := func(key, kind, body string) store.Object {
		return store.Object{Key: key, Kind: kind, Body: []byte(body)}
	}
	s := Build([]store.Object{
		o("1/a.json", store.KindReport, `{"account":"111122223333","id":"a","month":"2026-05","reported_at":"2026-05-02T12:00:00Z","spend_usd":10,"products":[{"product":"rancher","spend_usd":10}]}`),
		o("1/b.json", store.KindReport, `{"account":"111122223333","id":"b","month":"2026-05","reported_at":"2026-05-02T12:00:00Z","spend_usd":20}`),
		o("1/a/usage/2026-05.json", store.KindUsage, `{"account":"111122223333","id":"a","month":"2026-05","as_of":"2026-05-02T00:00:00Z","products":[{"product":"rancher","tracked_usd":7.5}]}`),
		// b's file is from an earlier month, so b keeps its budgets' spend.
		o("1/b/usage/2026-04.json", store.KindUsage, `{"account":"111122223333","id":"b","month":"2026-04","as_of":"2026-04-30T00:00:00Z","products":[{"product":"rancher","tracked_usd":3}]}`),
	}, 1, t0)
	a, b := s.Reports[0], s.Reports[1]
	if a.SpendUSD != 7.5 || a.SpendFrom != fleet.SpendFromUsage || a.Products[0].SpendUSD != 7.5 {
		t.Errorf("a: %+v", a)
	}
	if b.SpendUSD != 20 || b.SpendFrom != "" {
		t.Errorf("b: %+v", b)
	}
}

func TestMe(t *testing.T) {
	t0 := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)
	o := func(key, kind, body string) store.Object {
		return store.Object{Key: key, Kind: kind, Body: []byte(body), LastModified: t0}
	}
	s := Build([]store.Object{
		o("111122223333/b.json", store.KindReport, `{"account":"111122223333","id":"b","month":"2026-05","region":"us-west-2","people":[
			{"email":"alice@example.com","role":"bedrock-user-b-alice","set_up":true,"paused":true,"spend_usd":12,"limit_usd":50},
			{"email":"bob@example.com","role":"bedrock-user-b-bob","set_up":true,"spend_usd":99,"limit_usd":500}]}`),
		o("111122223333/b/usage/2026-05.json", store.KindUsage, `{"account":"111122223333","id":"b","month":"2026-05","as_of":"2026-05-10T00:00:00Z","people":[
			{"role":"bedrock-user-b-alice","tracked_usd":9,"days":[{"date":"2026-05-01","usd":4},{"date":"2026-05-03","usd":5}],"models":[{"key":"claude-haiku-4-5","usd":2},{"key":"claude-sonnet-4-5","usd":7}]},
			{"role":"bedrock-user-b-bob","tracked_usd":90,"days":[{"date":"2026-05-01","usd":90}],"models":[{"key":"claude-opus-4-1","usd":90}]}]}`),
		o("111122223333/b/usage/2026-03.json", store.KindUsage, `{"account":"111122223333","id":"b","month":"2026-03","people":[{"role":"bedrock-user-b-alice","tracked_usd":3}]}`),
	}, 1, t0)
	now := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	a := Resolve(caller(t, "111122223333/bedrock-user-b-alice"), nil, s.Groups, s.Accounts, s.Reports, nil)
	m := s.Me(a, "", now)
	if m == nil || !m.Live || m.Month != "2026-05" || !m.Found || m.Status != "paused" || m.SpendUSD != 12 || m.LimitUSD != 50 || m.Region != "us-west-2" {
		t.Fatalf("me = %+v", m)
	}
	if !m.Tracked || m.TrackedUSD != 9 || len(m.Models) != 2 || m.Models[0].Key != "claude-sonnet-4-5" || len(m.Days) != 11 || m.ForecastUSD == nil {
		t.Errorf("tracked = %+v", m)
	}
	want := []MonthUSD{{"2025-12", 0}, {"2026-01", 0}, {"2026-02", 0}, {"2026-03", 3}, {"2026-04", 0}, {"2026-05", 9}}
	if !slices.Equal(m.Months, want) {
		t.Errorf("months = %v", m.Months)
	}
	if m.PrevMonth != "2026-04" || m.PrevDays != nil || m.PrevUSD != nil || m.Pending {
		t.Errorf("no April usage: %s %v %v", m.PrevMonth, m.PrevDays, m.PrevUSD)
	}
	if !slices.Equal(m.Options, []string{"2026-05", "2026-03"}) {
		t.Errorf("options = %v", m.Options)
	}
	// A past month: its spend, days and models, no forecast; status and limit are today's.
	past := s.Me(a, "2026-03", now)
	if past.Live || !past.Tracked || past.TrackedUSD != 3 || past.ForecastUSD != nil || len(past.Days) != 31 || past.LimitUSD != 50 || past.Status != "paused" {
		t.Errorf("past = %+v", past)
	}
	if !slices.Equal(past.Months, m.Months) || !slices.Equal(past.Options, m.Options) {
		t.Errorf("past months = %v, options = %v", past.Months, past.Options)
	}
	// A month without the user's usage is not added to Options (the web handler falls back with a notice).
	if none := s.Me(a, "2026-01", now); none.Tracked || slices.Contains(none.Options, "2026-01") {
		t.Errorf("none = %+v", none)
	}
	// A longer history shows up to 12 months in the trend chart, from the user's first; Options
	// lists only months with the user's data (plus current month).
	long := Build([]store.Object{
		o("111122223333/b/usage/2025-07.json", store.KindUsage, `{"account":"111122223333","id":"b","month":"2025-07","people":[{"role":"bedrock-user-b-alice","tracked_usd":1}]}`),
		o("111122223333/b/usage/2026-04.json", store.KindUsage, `{"account":"111122223333","id":"b","month":"2026-04","as_of":"2026-05-01T00:00:00Z","people":[{"role":"bedrock-user-b-alice","tracked_usd":6,"days":[{"date":"2026-04-02","usd":6}]}]}`),
		o("111122223333/b/usage/2026-05.json", store.KindUsage, `{"account":"111122223333","id":"b","month":"2026-05","as_of":"2026-05-10T00:00:00Z","people":[{"role":"bedrock-user-b-alice","tracked_usd":9}]}`),
	}, 1, t0).Me(a, "", now)
	if len(long.Months) != 11 || long.Months[0] != (MonthUSD{"2025-07", 1}) || long.Months[9] != (MonthUSD{"2026-04", 6}) {
		t.Errorf("long months = %v", long.Months)
	}
	if len(long.PrevDays) != 30 || long.PrevDays[1].TrackedUSD != 6 || long.PrevUSD == nil || *long.PrevUSD != 6 {
		t.Errorf("prev days = %v", long.PrevDays)
	}
	if !slices.Equal(long.Options, []string{"2026-05", "2026-04", "2025-07"}) {
		t.Errorf("long options = %v", long.Options)
	}
	// Admins and people without a personal role have no My usage; a personal role not in the report
	// has no row, and nothing of anyone else.
	if s.Me(Access{Global: true}, "", now) != nil {
		t.Error("global admin has My usage")
	}
	m = s.Me(Access{Self: Self{Account: "111122223333", ID: "b", Role: "bedrock-user-b-carol"}}, "", now)
	if m.Found || m.CountsOnly || m.Tracked || m.Status != "not set up" || m.SpendUSD != 0 || m.Months != nil || !slices.Equal(m.Options, []string{"2026-05"}) {
		t.Errorf("carol = %+v", m)
	}
	// A setup that sends counts only (no people in its report): CountsOnly is true so /me explains
	// that per-person usage isn't sent rather than saying the role isn't in the report yet.
	co := Build([]store.Object{
		o("111122223333/co.json", store.KindReport, `{"account":"111122223333","id":"co","month":"2026-05","region":"us-west-2","users":{"onboarded":24,"set_up":11}}`),
	}, 1, t0).Me(Access{Self: Self{Account: "111122223333", ID: "co", Role: "bedrock-user-co-dko"}}, "", now)
	if co.Found || !co.CountsOnly || co.Tracked {
		t.Errorf("counts-only = %+v", co)
	}
}

func TestExplain(t *testing.T) {
	s := Build(objects(), 1, time.Now())
	global := []string{"arn:aws:iam::111122223333:role/fleet-*"}
	for role, want := range map[string][]Grant{
		"111122223333/fleet-admins": {{Tier: TierGlobal, Rule: "arn:aws:iam::111122223333:role/fleet-*"}},
		// A reader of two groups.
		"111122223333/shared": {{Tier: TierGroup, Scope: "ops", Rule: "arn:aws:iam::111122223333:role/shared"}, {Tier: TierGroup, Scope: "sec", Rule: "arn:aws:iam::111122223333:role/shared"}},
		// A group reader and a setup admin at once.
		"111122223333/setup-b": {{Tier: TierGroup, Scope: "ops", Rule: "arn:aws:iam::111122223333:role/setup-b"}, {Tier: TierSetup, Scope: "111122223333/b", Rule: "arn:aws:iam::111122223333:role/setup-b"}},
		// One role for two setups; a glob for the account.
		"111122223333/both":                 {{Tier: TierSetup, Scope: "111122223333/b", Rule: "arn:aws:iam::111122223333:role/both"}, {Tier: TierSetup, Scope: "111122223333/zz", Rule: "arn:aws:iam::111122223333:role/both"}},
		"444455556666/eu-ops":               {{Tier: TierGroup, Scope: "ops", Rule: "arn:aws:iam::444455556666:role/eu-ops"}, {Tier: TierAccount, Scope: "444455556666", Rule: "arn:aws:iam::444455556666:role/eu-*"}},
		"111122223333/bedrock-user-b-alice": {{Tier: TierUser, Scope: "111122223333/b", Rule: "bedrock-user-b-"}},
		"111122223333/nobody":               nil,
	} {
		c := caller(t, role)
		got := Explain(c, global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles)
		if !slices.Equal(got, want) {
			t.Errorf("%s: %+v, want %+v", role, got, want)
		}
		// Resolve is built from Explain, so the page's reasons are the access.
		a := Resolve(c, global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles)
		if (len(want) > 0) != a.Any() {
			t.Errorf("%s: access %+v for %d grants", role, a, len(want))
		}
	}
}

func TestDefaultAccountRoles(t *testing.T) {
	objs := append(objects(), store.Object{
		Key:          fleet.AccountDefaultsKey,
		Kind:         store.KindAccountDefaults,
		Body:         []byte(`{"schema":1,"roles":["AWSReservedSSO_AWSAdministratorAccess_*","AWSReservedSSO_AdministratorAccess_*"]}`),
		LastModified: time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC),
	})
	s := Build(objs, 1, time.Now())
	if !slices.Equal(s.DefaultAccountRoles, []string{"AWSReservedSSO_AWSAdministratorAccess_*", "AWSReservedSSO_AdministratorAccess_*"}) {
		t.Fatalf("DefaultAccountRoles = %v", s.DefaultAccountRoles)
	}
	global := []string{"arn:aws:iam::123456789012:role/fleet-admins"}

	// Account 777788889999 reports (777788889999/d.json) and has NO explicit AccountAdmin mapping:
	// matching role gets TierAccount with Default: true, and Snapshot.For scopes to 777788889999/d.json.
	c7 := caller(t, "777788889999/AWSReservedSSO_AWSAdministratorAccess_0123456789abcdef")
	grants := Explain(c7, global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles)
	want := []Grant{{Tier: TierAccount, Scope: "777788889999", Rule: "AWSReservedSSO_AWSAdministratorAccess_*", Default: true}}
	if !slices.Equal(grants, want) {
		t.Fatalf("unmapped reporting account: got %+v, want %+v", grants, want)
	}
	a7 := Resolve(c7, global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles)
	if a7.Roles() != "account:777788889999" {
		t.Fatalf("roles = %s", a7.Roles())
	}
	v7 := s.For(a7)
	if got := keys(v7); !slices.Equal(got, []string{"777788889999/d.json"}) {
		t.Fatalf("scoped reports = %v", got)
	}
	if v7.DefaultAccountRoles != nil {
		t.Fatalf("non-global view leaked DefaultAccountRoles: %v", v7.DefaultAccountRoles)
	}
	// Global view exposes DefaultAccountRoles.
	vg := s.For(Access{Global: true})
	if !slices.Equal(vg.DefaultAccountRoles, s.DefaultAccountRoles) {
		t.Fatalf("global view DefaultAccountRoles = %v", vg.DefaultAccountRoles)
	}

	// Account 111122223333 HAS an explicit AccountAdmin mapping (per-setup b/zz):
	// default role pattern MUST NOT override it!
	c1 := caller(t, "111122223333/AWSReservedSSO_AWSAdministratorAccess_0123456789abcdef")
	if got := Explain(c1, global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles); len(got) != 0 {
		t.Fatalf("explicit account mapping bypassed by default: %+v", got)
	}

	// Account 888899990000 has NO reports in the fleet: denied even with matching role.
	c8 := caller(t, "888899990000/AWSReservedSSO_AWSAdministratorAccess_0123456789abcdef")
	if got := Explain(c8, global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles); len(got) != 0 {
		t.Fatalf("non-reporting account granted by default: %+v", got)
	}

	// Non-matching role in unmapped reporting account 777788889999: denied.
	if got := Explain(caller(t, "777788889999/ReadOnly"), global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles); len(got) != 0 {
		t.Fatalf("non-matching role granted: %+v", got)
	}

	// IAM user with a name matching the pattern is NOT granted (only Kind == "role").
	u7, err := fleet.ParseCaller("arn:aws:iam::777788889999:user/AWSReservedSSO_AWSAdministratorAccess_abc")
	if err != nil {
		t.Fatal(err)
	}
	if got := Explain(u7, global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles); len(got) != 0 {
		t.Fatalf("IAM user granted by default role pattern: %+v", got)
	}

	// Bedrock user personal role remains unaffected.
	cu := caller(t, "111122223333/bedrock-user-b-alice")
	if got := Explain(cu, global, s.Groups, s.Accounts, s.Reports, s.DefaultAccountRoles); !slices.Equal(got, []Grant{{Tier: TierUser, Scope: "111122223333/b", Rule: "bedrock-user-b-"}}) {
		t.Fatalf("personal role affected: %+v", got)
	}
}
