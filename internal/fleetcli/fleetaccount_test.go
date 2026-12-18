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
	a, err := editAccount(nil, "111122223333", "", &name, []string{"arn:aws:iam::111122223333:role/b", "arn:aws:iam::111122223333:role/a", "arn:aws:iam::111122223333:role/b"}, nil)
	if err != nil || a.Name != "team-a" || strings.Join(a.Roles, ",") != "arn:aws:iam::111122223333:role/a"+","+"arn:aws:iam::111122223333:role/b" || a.Schema != 1 {
		t.Fatal(a, err)
	}
	b, err := editAccount(&a, "111122223333", "", nil, []string{"arn:aws:iam::111122223333:role/c"}, []string{"arn:aws:iam::111122223333:role/a"})
	if err != nil || b.Name != "team-a" || strings.Join(b.Roles, ",") != "arn:aws:iam::111122223333:role/b"+","+"arn:aws:iam::111122223333:role/c" || strings.Join(a.Roles, ",") != "arn:aws:iam::111122223333:role/a"+","+"arn:aws:iam::111122223333:role/b" {
		t.Fatal(b, a, err)
	}
	for _, c := range []struct {
		old         *fleet.AccountAdmin
		add, remove []string
		want        string
	}{
		{nil, nil, nil, "pass --role"},
		{&a, nil, []string{"arn:aws:iam::111122223333:role/zz"}, "has no role arn:aws:iam::111122223333:role/zz"},
		{&a, nil, []string{"arn:aws:iam::111122223333:role/a", "arn:aws:iam::111122223333:role/b"}, "fleet account remove 111122223333"},
		{&a, []string{"x y"}, nil, "x y"},
		{&a, []string{"arn:aws:iam::444455556666:role/x"}, nil, "not 111122223333"},
	} {
		if _, err := editAccount(c.old, "111122223333", "", nil, c.add, c.remove); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v %v: %v, want %q", c.add, c.remove, err, c.want)
		}
	}

	// Per-setup admins sit next to the account-wide ones, in the same file.
	d, err := editAccount(&b, "111122223333", "dev", nil, []string{"arn:aws:iam::111122223333:role/dev-team"}, nil)
	if err != nil || strings.Join(d.Roles, ",") != "arn:aws:iam::111122223333:role/b"+","+"arn:aws:iam::111122223333:role/c" || strings.Join(d.Setups["dev"].Roles, ",") != "arn:aws:iam::111122223333:role/dev-team" || b.Setups != nil {
		t.Fatal(d, b, err)
	}
	if got := strings.Join(accountDiff(&b, &d), "; "); got != "setup dev roles: add arn:aws:iam::111122223333:role/dev-team" {
		t.Fatal(got)
	}
	if _, err := editAccount(&d, "111122223333", "dev", nil, nil, []string{"arn:aws:iam::111122223333:role/b"}); err == nil || !strings.Contains(err.Error(), "111122223333/dev has no role arn:aws:iam::111122223333:role/b") {
		t.Error(err)
	}
	only, err := editAccount(nil, "111122223333", "dev", nil, []string{"arn:aws:iam::111122223333:role/dev-team"}, nil)
	if err != nil || len(only.Roles) != 0 || len(only.Setups) != 1 {
		t.Fatal(only, err)
	}
	if _, err := editAccount(&only, "111122223333", "dev", nil, nil, []string{"arn:aws:iam::111122223333:role/dev-team"}); err == nil || !strings.Contains(err.Error(), "fleet account remove") {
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
	if rows := accountRows([]fleet.AccountAdmin{d, only}); strings.Join(rows[0], "|") != "111122223333|team-a|arn:aws:iam::111122223333:role/b, arn:aws:iam::111122223333:role/c|dev: arn:aws:iam::111122223333:role/dev-team" || strings.Join(rows[1], "|") != "111122223333||-|dev: arn:aws:iam::111122223333:role/dev-team" {
		t.Error(rows)
	}
}

func TestAccountItems(t *testing.T) {
	ctx := context.Background()
	s3c := fakeS3{}
	now := func() time.Time { return time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC) }
	want := fleet.AccountAdmin{Schema: 1, Account: "111122223333", Name: "team-a", Roles: []string{"arn:aws:iam::111122223333:role/team-a-admins"}}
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
	more.Name, more.Roles = "", []string{"arn:aws:iam::111122223333:role/other"}
	items = accountItems(s3c, "central", "111122223333", &back, &more, now)
	if got := strings.Join(items[0].Details, "; "); got != "name: remove team-a; roles: add arn:aws:iam::111122223333:role/other; roles: remove arn:aws:iam::111122223333:role/team-a-admins" {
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

func TestEditAccountDefaults(t *testing.T) {
	d, err := editAccountDefaults(nil, []string{"AWSReservedSSO_AdministratorAccess_*", "AWSReservedSSO_AWSAdministratorAccess_*", "AWSReservedSSO_AdministratorAccess_*"}, nil)
	if err != nil || d == nil || strings.Join(d.Roles, ",") != "AWSReservedSSO_AWSAdministratorAccess_*,AWSReservedSSO_AdministratorAccess_*" {
		t.Fatal(d, err)
	}
	d2, err := editAccountDefaults(d, []string{"CustomAdmin"}, []string{"AWSReservedSSO_AdministratorAccess_*"})
	if err != nil || d2 == nil || strings.Join(d2.Roles, ",") != "AWSReservedSSO_AWSAdministratorAccess_*,CustomAdmin" {
		t.Fatal(d2, err)
	}
	// Removing the last role returns nil (delete).
	d3, err := editAccountDefaults(d2, nil, []string{"AWSReservedSSO_AWSAdministratorAccess_*", "CustomAdmin"})
	if err != nil || d3 != nil {
		t.Fatalf("removing last role: got %v %v, want nil nil", d3, err)
	}
	for _, c := range []struct {
		old         *fleet.AccountDefaults
		add, remove []string
		want        string
	}{
		{nil, nil, nil, "pass --role"},
		{d, nil, []string{"MissingRole"}, "has no role MissingRole"},
		{d, []string{"*"}, nil, "bare *"},
		{d, []string{"arn:aws:iam::111122223333:role/Admin"}, nil, "not an ARN"},
	} {
		// Check either "has no role" or "have no role".
		_, err := editAccountDefaults(c.old, c.add, c.remove)
		if err == nil {
			t.Errorf("%v %v: got nil, want %q", c.add, c.remove, c.want)
		} else if c.want == "has no role MissingRole" {
			if !strings.Contains(err.Error(), "have no role MissingRole") {
				t.Errorf("%v %v: %v", c.add, c.remove, err)
			}
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v %v: %v, want %q", c.add, c.remove, err, c.want)
		}
	}
}

func TestAccountDefaultItems(t *testing.T) {
	ctx := context.Background()
	s3c := fakeS3{}
	now := func() time.Time { return time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC) }
	want := fleet.AccountDefaults{Schema: 1, Roles: []string{"AWSReservedSSO_AWSAdministratorAccess_*"}}
	items := accountDefaultItems(s3c, "central", nil, &want, now)
	if got := ops(items); got != "create default account admins s3://central/_accounts/_default.json" {
		t.Fatal(got)
	}
	applyAll(t, items)
	back, err := readAccountDefaultsIfAny(ctx, s3c, "central")
	if err != nil || back == nil || !back.UpdatedAt.Equal(now()) || len(back.Roles) != 1 {
		t.Fatal(back, err)
	}
	if items := accountDefaultItems(s3c, "central", back, &want, now); (&plan.Plan{Items: items}).Changes() != 0 {
		t.Fatalf("not idempotent: %s", ops(items))
	}
	more := fleet.AccountDefaults{Schema: 1, Roles: []string{"AWSReservedSSO_AdministratorAccess_*"}}
	items = accountDefaultItems(s3c, "central", back, &more, now)
	if got := strings.Join(items[0].Details, "; "); got != "roles: add AWSReservedSSO_AdministratorAccess_*; roles: remove AWSReservedSSO_AWSAdministratorAccess_*" {
		t.Fatal(got)
	}
	applyAll(t, items)
	items = accountDefaultItems(s3c, "central", &more, nil, now)
	if got := ops(items); got != "delete default account admins s3://central/_accounts/_default.json" {
		t.Fatal(got)
	}
	applyAll(t, items)
	if len(s3c) != 0 {
		t.Fatal(s3c)
	}
	if got, err := readAccountDefaultsIfAny(ctx, s3c, "central"); got != nil || err != nil {
		t.Fatal(got, err)
	}
}

func TestAccountDefaultCmdValidation(t *testing.T) {
	a := New("test")
	var out strings.Builder
	a.Out, a.Err = &out, &out
	if code := a.Main(context.Background(), []string{"account", "default", "--clear", "--role", "Admin*"}); code != 1 || !strings.Contains(out.String(), "--clear can't be combined") {
		t.Fatalf("clear+role: code %d out %q", code, out.String())
	}
	out.Reset()
	if code := a.Main(context.Background(), []string{"account", "default", "--role", "arn:aws:iam::111122223333:role/Admin"}); code != 1 || !strings.Contains(out.String(), "not an ARN") {
		t.Fatalf("arn role: code %d out %q", code, out.String())
	}
}
