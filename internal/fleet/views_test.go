package fleet

import (
	"strings"
	"testing"
)

func TestNoPeopleWhy(t *testing.T) {
	off, on := false, true
	for _, tc := range []struct {
		name string
		r    Report
		want string
	}{
		{"too old", Report{Version: "1.0.3"}, "bedrock-admin 1.0.3 can't list users. To list them, upgrade bedrock-admin and run bedrock-admin apply: releases after 1.6.0 list users by default"},
		{"opt-in default", Report{Version: "1.6.0"}, "bedrock-admin 1.6.0 and earlier list users only with include_emails: true. To list them, upgrade bedrock-admin and run bedrock-admin apply"},
		{"opted out", Report{Version: "1.7.0", IncludeEmails: &off}, "Their admins opted out with include_emails: false under report: in bedrock.yaml. To list them, an admin removes that line"},
		{"opted out on dev", Report{Version: "dev", IncludeEmails: &off}, "opted out with include_emails: false"},
		{"old dev build", Report{Version: "dev", IncludeEmails: nil}, "list users only with include_emails: true"},
		{"on, nobody onboarded yet", Report{Version: "1.7.0", IncludeEmails: &on}, "list users only with include_emails: true"},
	} {
		if got := NoPeopleWhy(tc.r); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	// The opt-in advice must not name the setup's version, so setups on 1.2.0 to 1.6.0 share one notice.
	if NoPeopleWhy(Report{Version: "1.2.0"}) != NoPeopleWhy(Report{Version: "1.6.0"}) {
		t.Errorf("one cause, two notices")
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
