package fleet

import (
	"context"
	"strings"
	"testing"
)

func TestCheckAccountAdmin(t *testing.T) {
	ok := AccountAdmin{Account: "111122223333", Name: "team a", IdPGroups: []string{"bedrock-team-a"}}
	if err := ok.Check(); err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string]AccountAdmin{
		"short id":      {Account: "1111", IdPGroups: []string{"g"}},
		"no groups":     {Account: "111122223333"},
		"bad group":     {Account: "111122223333", IdPGroups: []string{"a b"}},
		"wildcard":      {Account: "111122223333", IdPGroups: []string{"admins*"}},
		"padded name":   {Account: "111122223333", Name: " a", IdPGroups: []string{"g"}},
		"control chars": {Account: "111122223333", Name: "a\nb", IdPGroups: []string{"g"}},
		"long name":     {Account: "111122223333", Name: strings.Repeat("x", 65), IdPGroups: []string{"g"}},
	} {
		if a.Check() == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestReadAccountAdmins(t *testing.T) {
	ctx := context.Background()
	s := store{}
	for _, a := range []AccountAdmin{{Account: "444455556666", IdPGroups: []string{"b"}}, {Account: "111122223333", IdPGroups: []string{"a"}}} {
		if err := PutAccountAdmin(ctx, s, "central", a); err != nil {
			t.Fatal(err)
		}
	}
	s[AccountKey("777788889999")] = []byte(`{"account":"777788889999"}`)
	s[AccountKey("222222222222")] = []byte(`{"account":"111122223333","idp_groups":["x"]}`)
	s["_accounts/sub/x.json"] = []byte(`{}`)
	got, problems, err := ReadAccountAdmins(ctx, s, "central")
	if err != nil || len(got) != 2 || got[0].Account != "111122223333" || got[1].Account != "444455556666" {
		t.Fatal(got, err)
	}
	if len(problems) != 2 {
		t.Errorf("problems %v", problems)
	}
}
