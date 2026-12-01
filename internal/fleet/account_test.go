package fleet

import (
	"context"
	"strings"
	"testing"
)

const (
	acctRole = "arn:aws:iam::111122223333:role/acct-admin"
	devRole  = "arn:aws:iam::111122223333:role/dev-*"
)

func TestCheckAccountAdmin(t *testing.T) {
	ok := AccountAdmin{Account: "111122223333", Name: "team a", Roles: []string{acctRole}}
	if err := ok.Check(); err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string]AccountAdmin{
		"short id":       {Account: "1111", Roles: []string{acctRole}},
		"no roles":       {Account: "111122223333"},
		"not an arn":     {Account: "111122223333", Roles: []string{"admins"}},
		"other account":  {Account: "111122223333", Roles: []string{"arn:aws:iam::444455556666:role/admin"}},
		"wildcard path":  {Account: "111122223333", Roles: []string{"arn:aws:iam::111122223333:role/*/admin"}},
		"padded name":    {Account: "111122223333", Name: " a", Roles: []string{acctRole}},
		"control chars":  {Account: "111122223333", Name: "a\nb", Roles: []string{acctRole}},
		"long name":      {Account: "111122223333", Name: strings.Repeat("x", 65), Roles: []string{acctRole}},
		"bad setup":      {Account: "111122223333", Setups: map[string]SetupAdmins{"Dev": {Roles: []string{acctRole}}}},
		"empty setup":    {Account: "111122223333", Roles: []string{acctRole}, Setups: map[string]SetupAdmins{"dev": {}}},
		"bad setup role": {Account: "111122223333", Setups: map[string]SetupAdmins{"dev": {Roles: []string{"arn:aws:iam::444455556666:role/x"}}}},
	} {
		if a.Check() == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestAccountGrants(t *testing.T) {
	both := "arn:aws:iam::111122223333:role/both"
	a := AccountAdmin{Account: "111122223333", Roles: []string{acctRole},
		Setups: map[string]SetupAdmins{"dev": {Roles: []string{devRole, both}}, "prod": {Roles: []string{"arn:aws:iam::111122223333:role/prod-team", both}}}}
	if err := a.Check(); err != nil {
		t.Fatal(err)
	}
	for arn, want := range map[string]string{
		"arn:aws:sts::111122223333:assumed-role/acct-admin/achen@example.com": "111122223333",
		"arn:aws:sts::111122223333:assumed-role/dev-team/achen":               "111122223333/dev",
		"arn:aws:sts::111122223333:assumed-role/both/s":                       "111122223333/dev,111122223333/prod",
		"arn:aws:sts::111122223333:assumed-role/other/s":                      "",
		"arn:aws:sts::444455556666:assumed-role/acct-admin/s":                 "",
		"arn:aws:iam::111122223333:user/acct-admin":                           "",
	} {
		c, err := ParseCaller(arn)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(a.Grants(c), ","); got != want {
			t.Errorf("%s: %s, want %s", arn, got, want)
		}
	}
	if !ContainsSetup("111122223333", "111122223333", "prod") || !ContainsSetup("111122223333/dev", "111122223333", "dev") ||
		ContainsSetup("111122223333/dev", "111122223333", "prod") || ContainsSetup("111122223333/dev", "111122223333", "dev2") {
		t.Error("ContainsSetup")
	}
	if got := strings.Join(a.AllRoles(), ","); got != acctRole+","+both+","+devRole+",arn:aws:iam::111122223333:role/prod-team" {
		t.Error(got)
	}
}

func TestReadAccountAdmins(t *testing.T) {
	ctx := context.Background()
	s := store{}
	for _, a := range []AccountAdmin{{Account: "444455556666", Roles: []string{"arn:aws:iam::444455556666:role/b"}}, {Account: "111122223333", Roles: []string{acctRole}}} {
		if err := PutAccountAdmin(ctx, s, "central", a); err != nil {
			t.Fatal(err)
		}
	}
	s[AccountKey("777788889999")] = []byte(`{"account":"777788889999"}`)
	s[AccountKey("222222222222")] = []byte(`{"account":"111122223333","roles":["arn:aws:iam::111122223333:role/x"]}`)
	s["_accounts/sub/x.json"] = []byte(`{}`)
	got, problems, err := ReadAccountAdmins(ctx, s, "central")
	if err != nil || len(got) != 2 || got[0].Account != "111122223333" || got[1].Account != "444455556666" {
		t.Fatal(got, err)
	}
	if len(problems) != 2 {
		t.Errorf("problems %v", problems)
	}
}
