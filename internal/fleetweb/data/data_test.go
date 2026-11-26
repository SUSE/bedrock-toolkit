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
		o("111122223333/b.json", store.KindReport, `{"account":"111122223333","id":"b","spend_usd":20}`),
		o("444455556666/c.json", store.KindReport, `{"account":"444455556666","id":"c","spend_usd":30}`),
		o("777788889999/d.json", store.KindReport, `{"account":"777788889999","id":"d","spend_usd":40}`),
		o("111122223333/a/usage/2026-05.json", store.KindUsage, `{"account":"111122223333","id":"a","month":"2026-05"}`),
		o("444455556666/c/usage/2026-05.json", store.KindUsage, `{"account":"444455556666","id":"c","month":"2026-05"}`),
		o("777788889999/d/usage/2026-04.json", store.KindUsage, `{"account":"777788889999","id":"d","month":"2026-04"}`),
		// eng: a whole account; ops: one setup of it and another account's setup.
		o("_groups/eng.json", store.KindGroup, `{"name":"eng","members":["111122223333"],"idp_groups":["idp-eng"]}`),
		o("_groups/ops.json", store.KindGroup, `{"name":"ops","members":["111122223333/a","444455556666/c"],"idp_groups":["idp-ops","idp-shared"]}`),
		o("_groups/sec.json", store.KindGroup, `{"name":"sec","members":["777788889999/d"],"idp_groups":["idp-shared"]}`),
		o("_groups/bad.json", store.KindInvalid, `says it is group "x"`),
		// Account admins: of one setup of a two-setup account; of c's account; of an account with no setups.
		o("_accounts/111122223333.json", store.KindAccount, `{"account":"111122223333","setups":{"b":{"idp_groups":["idp-setup-b","idp-both"]},"zz":{"idp_groups":["idp-both"]}}}`),
		o("_accounts/444455556666.json", store.KindAccount, `{"account":"444455556666","name":"eu","idp_groups":["idp-acct-c"]}`),
		o("_accounts/999900001111.json", store.KindAccount, `{"account":"999900001111","idp_groups":["idp-empty"]}`),
	}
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
	global := []string{"idp-fleet-admins"}
	for _, c := range []struct {
		name     string
		idp      []string
		roles    string
		reports  []string
		groups   []string
		usage    []string
		problems int
	}{
		{"global", []string{"x", "idp-fleet-admins"}, "global",
			[]string{"111122223333/a.json", "111122223333/b.json", "444455556666/c.json", "777788889999/d.json"},
			[]string{"eng", "ops", "sec"},
			[]string{"2026-04 777788889999/d.json", "2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 1},
		{"one group (account)", []string{"idp-eng"}, "group:eng",
			[]string{"111122223333/a.json", "111122223333/b.json"}, []string{"eng"},
			[]string{"2026-05 111122223333/a.json"}, 0},
		{"one group (setups)", []string{"idp-ops"}, "group:ops",
			[]string{"111122223333/a.json", "444455556666/c.json"}, []string{"ops"},
			[]string{"2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"overlapping groups, each setup once", []string{"idp-eng", "idp-ops"}, "group:eng,ops",
			[]string{"111122223333/a.json", "111122223333/b.json", "444455556666/c.json"}, []string{"eng", "ops"},
			[]string{"2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"one IdP group in two fleet groups", []string{"idp-shared"}, "group:ops,sec",
			[]string{"111122223333/a.json", "444455556666/c.json", "777788889999/d.json"}, []string{"ops", "sec"},
			[]string{"2026-04 777788889999/d.json", "2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"account admin", []string{"idp-acct-c"}, "account:444455556666",
			[]string{"444455556666/c.json"}, nil, []string{"2026-05 444455556666/c.json"}, 0},
		{"group and account admin: the union", []string{"idp-eng", "idp-acct-c"}, "group:eng;account:444455556666",
			[]string{"111122223333/a.json", "111122223333/b.json", "444455556666/c.json"}, []string{"eng"},
			[]string{"2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"account admin, overlapping a group, each setup once", []string{"idp-ops", "idp-acct-c"}, "group:ops;account:444455556666",
			[]string{"111122223333/a.json", "444455556666/c.json"}, []string{"ops"},
			[]string{"2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 0},
		{"setup admin: one setup, not its siblings", []string{"idp-setup-b"}, "account:111122223333/b",
			[]string{"111122223333/b.json"}, nil, nil, 0},
		{"setup admin of a setup without a report yet", []string{"idp-both"}, "account:111122223333/b,111122223333/zz",
			[]string{"111122223333/b.json"}, nil, nil, 0},
		{"setup and account admin", []string{"idp-setup-b", "idp-acct-c"}, "account:111122223333/b,444455556666",
			[]string{"111122223333/b.json", "444455556666/c.json"}, nil, []string{"2026-05 444455556666/c.json"}, 0},
		{"account admin of an account without setups", []string{"idp-empty"}, "account:999900001111", nil, nil, nil, 0},
		{"global wins over account", []string{"idp-acct-c", "idp-fleet-admins"}, "global",
			[]string{"111122223333/a.json", "111122223333/b.json", "444455556666/c.json", "777788889999/d.json"},
			[]string{"eng", "ops", "sec"},
			[]string{"2026-04 777788889999/d.json", "2026-05 111122223333/a.json", "2026-05 444455556666/c.json"}, 1},
		{"none", []string{"idp-other"}, "none", nil, nil, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := Resolve(c.idp, global, s.Groups, s.Accounts)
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
				if !a.Global && (m.IdPGroups != nil || m.Setups != nil) {
					t.Errorf("sees the IdP groups or setups of account %s's admins: %+v", m.Account, m)
				}
			}
			if len(v.Problems) != c.problems {
				t.Errorf("problems = %v", v.Problems)
			}
		})
	}
}

func TestResolveFollowsCurrentGroups(t *testing.T) {
	s := Build(objects(), 1, time.Now())
	if a := Resolve([]string{"idp-eng"}, nil, s.Groups, s.Accounts); !slices.Equal(a.Groups, []string{"eng"}) {
		t.Fatalf("access = %+v", a)
	}
	// The IdP group is removed from the fleet group: access ends at once.
	objs := objects()
	objs[7].Body = []byte(`{"name":"eng","members":["111122223333"],"idp_groups":["idp-other"]}`)
	s = Build(objs, 2, time.Now())
	if a := Resolve([]string{"idp-eng"}, nil, s.Groups, s.Accounts); a.Any() {
		t.Fatalf("access = %+v", a)
	}
	// Likewise for an account's admins.
	objs[len(objs)-2].Body = []byte(`{"account":"444455556666","idp_groups":["idp-other"]}`)
	s = Build(objs, 3, time.Now())
	if a := Resolve([]string{"idp-acct-c"}, nil, s.Groups, s.Accounts); a.Any() {
		t.Fatalf("access = %+v", a)
	}
}

func TestRelevant(t *testing.T) {
	s := Build(objects(), 1, time.Now())
	got := Relevant([]string{"Everyone", "idp-ops", "idp-acct-c", "idp-fleet-admins", "idp-ops", "idp-setup-b"}, []string{"idp-fleet-admins"}, s.Groups, s.Accounts)
	if !slices.Equal(got, []string{"idp-acct-c", "idp-fleet-admins", "idp-ops", "idp-setup-b"}) {
		t.Fatalf("relevant = %v", got)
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
