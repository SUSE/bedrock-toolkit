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
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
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
		{"setup admin of a setup without a report yet", "111122223333/both", "setup:111122223333/b,111122223333/zz",
			[]string{"111122223333/b.json"}, nil, nil, 0},
		{"setup admin and group reader: the union", "111122223333/setup-b", "group:ops;setup:111122223333/b",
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

func TestNarrow(t *testing.T) {
	groups := []fleet.Group{
		{Name: "platform-runtime-core", Members: []string{"671343804549"}},
		{Name: "single-setup", Members: []string{"671343804549/kernelcore1"}},
		{Name: "other-team", Members: []string{"999988887777"}},
	}
	cGlobal := caller(t, "123456789012/fleet-admins")
	cGroupWhole := caller(t, "123456789012/platform-reader")
	cGroupSetup := caller(t, "123456789012/single-reader")
	cAcct := caller(t, "671343804549/acct-admin")
	cSetup := caller(t, "671343804549/setup-admin")
	cUser := caller(t, "671343804549/bedrock-user-kernelcore1-alice")
	cNone := caller(t, "671343804549/nobody")

	aGlobal := Access{Global: true}
	aGroupWhole := Access{Groups: []string{"platform-runtime-core"}}
	aGroupSetup := Access{Groups: []string{"single-setup"}}
	aGroupOther := Access{Groups: []string{"other-team"}}
	aAcct := Access{Accounts: []string{"671343804549"}}
	aSetup := Access{Accounts: []string{"671343804549/kernelcore1"}}
	aApply := Access{SetupAdmins: []string{"671343804549/kernelcore1"}}
	aBoth := Access{Groups: []string{"platform-runtime-core"}, Accounts: []string{"671343804549"}, Self: Self{Account: "671343804549", ID: "kernelcore1", Role: "bedrock-user-kernelcore1-alice"}}
	aUser := Access{Self: Self{Account: "671343804549", ID: "kernelcore1", Role: "bedrock-user-kernelcore1-alice"}}

	// Old CLI (empty view): unchanged behavior for every role, including apply-recorded SetupAdmins.
	if got, deny := Narrow(aBoth, cAcct, groups, weblogin.View{}); deny != "" || !slices.Equal(got.Groups, aBoth.Groups) || !slices.Equal(got.Accounts, aBoth.Accounts) || got.Self != aBoth.Self {
		t.Fatalf("empty view changed access: %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aApply, cSetup, groups, weblogin.View{}); deny != "" || !slices.Equal(got.SetupAdmins, aApply.SetupAdmins) {
		t.Fatalf("empty view dropped SetupAdmins: %+v deny=%q", got, deny)
	}

	// ViewSetup: global, explicit single-setup, apply-recorded setup admin, group with whole account,
	// and group with matching setup all narrow to setup with no groups.
	vSetup := weblogin.View{Kind: weblogin.ViewSetup, Account: "671343804549", ID: "kernelcore1"}
	for name, tc := range map[string]struct {
		a Access
		c fleet.Caller
	}{
		"global":           {aGlobal, cGlobal},
		"setup":            {aSetup, cSetup},
		"apply":            {aApply, cSetup},
		"group-whole-acct": {aGroupWhole, cGroupWhole},
		"group-setup":      {aGroupSetup, cGroupSetup},
		"both":             {aBoth, cAcct},
	} {
		got, deny := Narrow(tc.a, tc.c, groups, vSetup)
		if deny != "" || got.Global || len(got.Groups) != 0 || got.Self.Role != "" || !slices.Equal(got.Accounts, []string{"671343804549/kernelcore1"}) {
			t.Errorf("ViewSetup %s: got %+v deny=%q", name, got, deny)
		}
	}

	// ViewSetup denials (no fallback to broader view): whole-account grants (explicit or default)
	// are denied with a hint to use bedrock-fleet web login.
	if got, deny := Narrow(aAcct, cAcct, groups, vSetup); got.Any() || !strings.Contains(deny, "bedrock-fleet web login") {
		t.Errorf("ViewSetup whole-account: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aGroupOther, cGroupWhole, groups, vSetup); got.Any() || !strings.Contains(deny, "bedrock-fleet web login") {
		t.Errorf("ViewSetup unrelated group: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aUser, cUser, groups, vSetup); got.Any() || !strings.Contains(deny, "bedrock web login") {
		t.Errorf("ViewSetup user: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(Access{Accounts: []string{"671343804549/other"}}, cSetup, groups, vSetup); got.Any() || deny == "" {
		t.Errorf("ViewSetup wrong setup: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(Access{SetupAdmins: []string{"671343804549/other"}}, cSetup, groups, vSetup); got.Any() || !strings.Contains(deny, "bedrock-admin") {
		t.Errorf("ViewSetup wrong apply setup: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(Access{}, cNone, groups, vSetup); got.Any() || deny != "" {
		t.Errorf("ViewSetup no access: got %+v deny=%q", got, deny)
	}

	// ViewFleet: serves global, group, and account (whole or partial setup) admins; drops apply-only
	// setup admins and personal user roles, denying them with hints to their commands.
	vFleet := weblogin.View{Kind: weblogin.ViewFleet}
	if got, deny := Narrow(aGlobal, cGlobal, groups, vFleet); deny != "" || !got.Global {
		t.Errorf("ViewFleet global: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aBoth, cAcct, groups, vFleet); deny != "" || got.Global || !slices.Equal(got.Groups, []string{"platform-runtime-core"}) || !slices.Equal(got.Accounts, []string{"671343804549"}) || got.Self.Role != "" {
		t.Errorf("ViewFleet both: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aAcct, cAcct, groups, vFleet); deny != "" || !slices.Equal(got.Accounts, []string{"671343804549"}) {
		t.Errorf("ViewFleet acct: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aSetup, cSetup, groups, vFleet); deny != "" || !slices.Equal(got.Accounts, []string{"671343804549/kernelcore1"}) {
		t.Errorf("ViewFleet setup-only acct: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aApply, cSetup, groups, vFleet); got.Any() || !strings.Contains(deny, "bedrock-admin web login") {
		t.Errorf("ViewFleet apply-only: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aUser, cUser, groups, vFleet); got.Any() || !strings.Contains(deny, "bedrock web login") {
		t.Errorf("ViewFleet user: got %+v deny=%q", got, deny)
	}

	// ViewUser: personal role only; admins denied naming their command.
	vUser := weblogin.View{Kind: weblogin.ViewUser}
	if got, deny := Narrow(aBoth, cUser, groups, vUser); deny != "" || got.Global || len(got.Groups) != 0 || len(got.Accounts) != 0 || got.Self != aBoth.Self {
		t.Errorf("ViewUser both: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aGlobal, cGlobal, groups, vUser); got.Any() || !strings.Contains(deny, "bedrock-fleet web login") {
		t.Errorf("ViewUser global: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aAcct, cAcct, groups, vUser); got.Any() || !strings.Contains(deny, "bedrock-fleet web login") {
		t.Errorf("ViewUser acct: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aApply, cSetup, groups, vUser); got.Any() || !strings.Contains(deny, "bedrock-admin web login") {
		t.Errorf("ViewUser apply: got %+v deny=%q", got, deny)
	}

	// NarrowGrants keeps only matching grants (TierAccount excluded from ViewSetup, TierSetupAdmin excluded from ViewFleet).
	grants := []Grant{
		{Tier: TierGroup, Scope: "platform-runtime-core", Rule: "arn:aws:iam::123456789012:role/platform-reader"},
		{Tier: TierGroup, Scope: "other-team", Rule: "arn:aws:iam::123456789012:role/platform-reader"},
		{Tier: TierAccount, Scope: "671343804549", Rule: "arn:aws:iam::671343804549:role/acct-admin"},
		{Tier: TierSetupAdmin, Scope: "671343804549/kernelcore1", Rule: "arn:aws:iam::671343804549:role/setup-admin"},
		{Tier: TierUser, Scope: "671343804549/kernelcore1", Rule: "bedrock-user-kernelcore1-"},
	}
	if ng := NarrowGrants(grants, groups, vSetup); len(ng) != 2 || ng[0].Tier != TierGroup || ng[1].Tier != TierSetupAdmin {
		t.Errorf("NarrowGrants setup: got %+v", ng)
	}
	if ng := NarrowGrants(grants, groups, vFleet); len(ng) != 3 {
		t.Errorf("NarrowGrants fleet: got %+v", ng)
	}
	if ng := NarrowGrants(grants, groups, vUser); len(ng) != 1 || ng[0].Tier != TierUser {
		t.Errorf("NarrowGrants user: got %+v", ng)
	}
}

func TestSetupAdminFromApply(t *testing.T) {
	reports := []fleet.Report{
		{
			Schema: 1, Account: "777788889999", ID: "team-a",
			AdminRoles: []string{
				"arn:aws:iam::777788889999:role/TeamAAdmin",
				"arn:aws:iam::999900001111:role/CrossAcct", // must never match
			},
		},
		// Old report without admin_roles behaves as before.
		{Schema: 1, Account: "777788889999", ID: "legacy"},
	}
	defaults := []string{"AWSReservedSSO_AWSAdministratorAccess_*"}
	snap := &Snapshot{Reports: reports, DefaultAccountRoles: defaults}

	// Same-account apply role gets TierSetupAdmin for team-a only.
	cTeamA := caller(t, "777788889999/TeamAAdmin")
	grants := Explain(cTeamA, nil, nil, nil, reports, defaults)
	want := []Grant{{Tier: TierSetupAdmin, Scope: "777788889999/team-a", Rule: "arn:aws:iam::777788889999:role/TeamAAdmin"}}
	if !slices.Equal(grants, want) {
		t.Fatalf("Explain apply role: got %+v want %+v", grants, want)
	}
	aTeamA := Resolve(cTeamA, nil, nil, nil, reports, defaults)
	if !aTeamA.Admin() || !slices.Equal(aTeamA.SetupAdmins, []string{"777788889999/team-a"}) {
		t.Fatalf("Resolve apply role: %+v", aTeamA)
	}
	if v := snap.For(aTeamA); len(v.Reports) != 1 || v.Reports[0].ID != "team-a" {
		t.Fatalf("Snapshot.For apply role: got %+v", v.Reports)
	}
	// Cross-account role listed in report is never granted access.
	cCross := caller(t, "999900001111/CrossAcct")
	if got := Explain(cCross, nil, nil, nil, reports, defaults); len(got) != 0 {
		t.Fatalf("cross-account admin_roles should be ignored: got %+v", got)
	}
	// Default-pattern role gets TierAccount (works on ViewFleet, denied on ViewSetup with hint).
	cDef := caller(t, "777788889999/AWSReservedSSO_AWSAdministratorAccess_abcdef0123456789")
	aDef := Resolve(cDef, nil, nil, nil, reports, defaults)
	if got, deny := Narrow(aDef, cDef, nil, weblogin.View{Kind: weblogin.ViewSetup, Account: "777788889999", ID: "team-a"}); got.Any() || !strings.Contains(deny, "bedrock-fleet web login") {
		t.Fatalf("default pattern on ViewSetup: got %+v deny=%q", got, deny)
	}
	if got, deny := Narrow(aDef, cDef, nil, weblogin.View{Kind: weblogin.ViewFleet}); deny != "" || !slices.Equal(got.Accounts, []string{"777788889999"}) {
		t.Fatalf("default pattern on ViewFleet: got %+v deny=%q", got, deny)
	}
}

func TestSnapshotForAppliedByStripping(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	apA := []fleet.Applier{{Identity: "alice@example.com", ARN: "arn:aws:iam::111122223333:role/Admin", AppliedAt: t0, Version: "v2.7.1"}}
	apB := []fleet.Applier{{Identity: "bob@example.com", ARN: "arn:aws:iam::444455556666:role/Admin", AppliedAt: t0, Version: "v2.7.1"}}
	snap := &Snapshot{
		Reports: []fleet.Report{
			{Schema: 1, Account: "111122223333", ID: "a1", AppliedBy: apA},
			{Schema: 1, Account: "444455556666", ID: "b1", AppliedBy: apB},
		},
		Groups: []fleet.Group{{Schema: 1, Name: "team-a", Members: []string{"111122223333/a1"}}},
	}

	// Global admin keeps AppliedBy on all reports.
	vGlobal := snap.For(Access{Global: true})
	if len(vGlobal.Reports) != 2 || len(vGlobal.Reports[0].AppliedBy) != 1 || len(vGlobal.Reports[1].AppliedBy) != 1 {
		t.Fatalf("global should see all AppliedBy: %+v", vGlobal.Reports)
	}
	// Group admin keeps AppliedBy on group-matched reports.
	vGroup := snap.For(Access{Groups: []string{"team-a"}})
	if len(vGroup.Reports) != 1 || len(vGroup.Reports[0].AppliedBy) != 1 || vGroup.Reports[0].AppliedBy[0].Identity != "alice@example.com" {
		t.Fatalf("group admin should see AppliedBy on group setups: %+v", vGroup.Reports)
	}
	// Account admin has AppliedBy stripped.
	vAcct := snap.For(Access{Accounts: []string{"444455556666"}})
	if len(vAcct.Reports) != 1 || len(vAcct.Reports[0].AppliedBy) != 0 {
		t.Fatalf("account admin must not see AppliedBy: %+v", vAcct.Reports)
	}
	// Setup admin has AppliedBy stripped.
	vSetup := snap.For(Access{SetupAdmins: []string{"111122223333/a1"}})
	if len(vSetup.Reports) != 1 || len(vSetup.Reports[0].AppliedBy) != 0 {
		t.Fatalf("setup admin must not see AppliedBy: %+v", vSetup.Reports)
	}
	// Hybrid caller (group team-a for a1 + account 444455556666 for b1 outside team-a):
	// keeps AppliedBy for a1, strips AppliedBy for b1.
	vHybrid := snap.For(Access{Groups: []string{"team-a"}, Accounts: []string{"444455556666"}})
	if len(vHybrid.Reports) != 2 {
		t.Fatalf("hybrid reports len=%d", len(vHybrid.Reports))
	}
	if len(vHybrid.Reports[0].AppliedBy) != 1 || vHybrid.Reports[0].AppliedBy[0].Identity != "alice@example.com" {
		t.Errorf("hybrid should keep AppliedBy on group-matched a1: %+v", vHybrid.Reports[0].AppliedBy)
	}
	if len(vHybrid.Reports[1].AppliedBy) != 0 {
		t.Errorf("hybrid must strip AppliedBy on account-only b1: %+v", vHybrid.Reports[1].AppliedBy)
	}
	// Underlying snapshot must remain unmodified.
	if len(snap.Reports[1].AppliedBy) != 1 {
		t.Errorf("Snapshot.Reports was mutated: %+v", snap.Reports[1].AppliedBy)
	}
}

func TestSnapshotForConfigSnapshotGlobalOnly(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	cfgA := &fleet.ConfigSnapshot{AppliedAt: t0, YAML: "id: a1\naccount: \"111122223333\"\n"}
	cfgB := &fleet.ConfigSnapshot{AppliedAt: t0, YAML: "id: b1\naccount: \"444455556666\"\n"}
	snap := &Snapshot{
		Reports: []fleet.Report{
			{Schema: 1, Account: "111122223333", ID: "a1", Config: cfgA},
			{Schema: 1, Account: "444455556666", ID: "b1", Config: cfgB},
		},
		Groups: []fleet.Group{{Schema: 1, Name: "team-a", Members: []string{"111122223333/a1"}}},
	}

	// Global admin keeps Config on all reports.
	vGlobal := snap.For(Access{Global: true})
	if len(vGlobal.Reports) != 2 || vGlobal.Reports[0].Config == nil || vGlobal.Reports[1].Config == nil {
		t.Fatalf("global admin should keep Config: %+v", vGlobal.Reports)
	}

	// Every non-global tier (group, account, setup admin, hybrid group+account) must have Config stripped.
	for name, ac := range map[string]Access{
		"group":   {Groups: []string{"team-a"}},
		"account": {Accounts: []string{"444455556666"}},
		"setup":   {SetupAdmins: []string{"111122223333/a1"}},
		"hybrid":  {Groups: []string{"team-a"}, Accounts: []string{"444455556666"}},
	} {
		v := snap.For(ac)
		if len(v.Reports) == 0 {
			t.Fatalf("%s: expected at least one report", name)
		}
		for _, r := range v.Reports {
			if r.Config != nil {
				t.Errorf("%s admin must not receive Report.Config on %s/%s", name, r.Account, r.ID)
			}
		}
	}

	// Underlying snapshot must remain unmodified.
	if snap.Reports[0].Config == nil || snap.Reports[1].Config == nil {
		t.Errorf("Snapshot.Reports.Config was mutated")
	}
}
