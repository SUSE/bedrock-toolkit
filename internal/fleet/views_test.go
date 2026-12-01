package fleet

import (
	"strings"
	"testing"
)

func TestNoPeopleWhy(t *testing.T) {
	for v, want := range map[string]string{
		"1.0.3": "upgrade to 1.1.0 or later",
		"1.6.0": "include_emails is off. To list them, set include_emails: true",
		"dev":   "include_emails is off",
	} {
		if got := NoPeopleWhy(Report{Version: v}); !strings.Contains(got, want) || (v != "1.0.3" && strings.Contains(got, "upgrade")) {
			t.Errorf("%s: %q, want %q", v, got, want)
		}
	}
}

func TestListUsersGroupsCountsOnly(t *testing.T) {
	rs := []Report{
		{Account: "111122223333", ID: "a", Status: StatusActive, Version: "1.6.0", Users: Counts{Onboarded: 4}},
		{Account: "111122223333", ID: "b", Status: StatusActive, Version: "1.5.0", Users: Counts{Onboarded: 6}},
		{Account: "444455556666", ID: "c", Status: StatusActive, Version: "1.0.0", Users: Counts{Onboarded: 1}},
	}
	out := ListUsers(rs, "", nil)
	if len(out.CountsOnly) != 2 || len(out.CountsOnly[0].Setups) != 2 || out.CountsOnly[0].Onboarded != 10 {
		t.Fatalf("%+v", out.CountsOnly)
	}
	if got := out.CountsOnly[0].Summary(); !strings.HasPrefix(got, "2 setups (10 onboarded users) send counts only, so their users aren't listed") {
		t.Errorf("%q", got)
	}
}
