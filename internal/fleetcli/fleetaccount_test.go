package fleetcli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
)

func TestEditAccount(t *testing.T) {
	name := "team-a"
	a, err := editAccount(nil, "111122223333", "", &name, []string{"b", "a", "b"}, nil)
	if err != nil || a.Name != "team-a" || strings.Join(a.IdPGroups, ",") != "a,b" || a.Schema != 1 {
		t.Fatal(a, err)
	}
	b, err := editAccount(&a, "111122223333", "", nil, []string{"c"}, []string{"a"})
	if err != nil || b.Name != "team-a" || strings.Join(b.IdPGroups, ",") != "b,c" || strings.Join(a.IdPGroups, ",") != "a,b" {
		t.Fatal(b, a, err)
	}
	for _, c := range []struct {
		old         *fleet.AccountAdmin
		add, remove []string
		want        string
	}{
		{nil, nil, nil, "pass --idp-group"},
		{&a, nil, []string{"zz"}, "has no IdP group zz"},
		{&a, nil, []string{"a", "b"}, "fleet account remove 111122223333"},
		{&a, []string{"x y"}, nil, "x y"},
	} {
		if _, err := editAccount(c.old, "111122223333", "", nil, c.add, c.remove); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v %v: %v, want %q", c.add, c.remove, err, c.want)
		}
	}

	// Per-setup admins sit next to the account-wide ones, in the same file.
	d, err := editAccount(&b, "111122223333", "dev", nil, []string{"dev-team"}, nil)
	if err != nil || strings.Join(d.IdPGroups, ",") != "b,c" || strings.Join(d.Setups["dev"].IdPGroups, ",") != "dev-team" || b.Setups != nil {
		t.Fatal(d, b, err)
	}
	if got := strings.Join(accountDiff(&b, &d), "; "); got != "setup dev IdP groups: add dev-team" {
		t.Fatal(got)
	}
	if _, err := editAccount(&d, "111122223333", "dev", nil, nil, []string{"b"}); err == nil || !strings.Contains(err.Error(), "111122223333/dev has no IdP group b") {
		t.Error(err)
	}
	only, err := editAccount(nil, "111122223333", "dev", nil, []string{"dev-team"}, nil)
	if err != nil || len(only.IdPGroups) != 0 || len(only.Setups) != 1 {
		t.Fatal(only, err)
	}
	if _, err := editAccount(&only, "111122223333", "dev", nil, nil, []string{"dev-team"}); err == nil || !strings.Contains(err.Error(), "fleet account remove") {
		t.Error(err)
	}
	e, err := removeAccountTarget(&d, "111122223333", "dev")
	if err != nil || e == nil || e.Setups != nil || len(d.Setups) != 1 {
		t.Fatal(e, err)
	}
	if e, err := removeAccountTarget(&only, "111122223333", "dev"); e != nil || err != nil {
		t.Fatal("removing the last setup deletes the file", e, err)
	}
	if _, err := removeAccountTarget(&d, "111122223333", "prod"); err == nil {
		t.Error("removed a setup without admins")
	}
	if e, err := removeAccountTarget(&d, "111122223333", ""); e != nil || err != nil {
		t.Fatal(e, err)
	}
	for _, bad := range []string{"11112222333", "111122223333/Dev", "111122223333/"} {
		if _, _, err := parseAccountTarget(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if rows := accountRows([]fleet.AccountAdmin{d, only}); strings.Join(rows[0], "|") != "111122223333|team-a|b, c|dev: dev-team" || strings.Join(rows[1], "|") != "111122223333||-|dev: dev-team" {
		t.Error(rows)
	}
}

func TestAccountItems(t *testing.T) {
	ctx := context.Background()
	s3c := fakeS3{}
	now := func() time.Time { return time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC) }
	want := fleet.AccountAdmin{Schema: 1, Account: "111122223333", Name: "team-a", IdPGroups: []string{"team-a-admins"}}
	items := accountItems(s3c, "central", "111122223333", nil, &want, now)
	if got := ops(items); got != "create account admins s3://central/_accounts/111122223333.json" {
		t.Fatal(got)
	}
	applyAll(t, items)
	back, err := fleet.ReadAccountAdmin(ctx, s3c, "central", "111122223333")
	if err != nil || !back.UpdatedAt.Equal(now()) || back.Name != "team-a" {
		t.Fatal(back, err)
	}
	if items := accountItems(s3c, "central", "111122223333", &back, &want, now); (&plan.Plan{Items: items}).Changes() != 0 {
		t.Fatalf("not idempotent: %s", ops(items))
	}
	more := want
	more.Name, more.IdPGroups = "", []string{"other"}
	items = accountItems(s3c, "central", "111122223333", &back, &more, now)
	if got := strings.Join(items[0].Details, "; "); got != "name: remove team-a; IdP groups: add other; IdP groups: remove team-a-admins" {
		t.Fatal(got)
	}
	items = accountItems(s3c, "central", "111122223333", &back, nil, now)
	if got := ops(items); got != "delete account admins s3://central/_accounts/111122223333.json" {
		t.Fatal(got)
	}
	applyAll(t, items)
	if len(s3c) != 0 {
		t.Fatal(s3c)
	}
	if got, err := readAccountIfAny(ctx, s3c, "central", "111122223333"); got != nil || err != nil {
		t.Fatal(got, err)
	}
}
