package fleet

import (
	"strings"
	"testing"

	"github.com/SUSE/bedrock-toolkit/internal/usage"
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

func TestSummarizeGroupUsesMonthlyUsage(t *testing.T) {
	g := Group{Name: "dev-test", Members: []string{"111122223333/a", "444455556666/b"}}
	reports := []Report{
		{Account: "111122223333", ID: "a", Status: StatusActive, Month: "2026-12", SpendUSD: 0, Users: Counts{Onboarded: 10}},
		{Account: "444455556666", ID: "b", Status: StatusActive, Month: "2026-12", SpendUSD: 5, Users: Counts{Onboarded: 20}},
	}
	us := map[string]*usage.FleetUsage{
		Key("111122223333", "a"): {
			Month: "2026-11", AsOf: "2026-11-30T21:00:00Z",
			Days:     []usage.FleetDay{{Date: "2026-11-15", TrackedUSD: 227.0}},
			Products: []usage.FleetProduct{{Product: "suseai", TrackedUSD: 227.0, ActiveUsers: 4, Onboarded: 10}},
		},
		Key("444455556666", "b"): {
			Month: "2026-11", AsOf: "2026-11-30T21:00:00Z",
			Days:     []usage.FleetDay{{Date: "2026-11-20", TrackedUSD: 44.0}},
			Products: []usage.FleetProduct{{Product: "trento", TrackedUSD: 44.0, ActiveUsers: 8, Onboarded: 20}},
		},
	}
	got := SummarizeGroup(g, reports, us, "2026-11")
	if got.SpendUSD != 271.0 {
		t.Errorf("SpendUSD = %.2f, want 271.00", got.SpendUSD)
	}
	if got.Active == nil || *got.Active != 12 {
		t.Errorf("Active = %v, want 12", got.Active)
	}
	// Without monthly usage, fall back to report spend when report.Month matches.
	gotFallback := SummarizeGroup(g, reports, nil, "2026-12")
	if gotFallback.SpendUSD != 5.0 {
		t.Errorf("fallback SpendUSD = %.2f, want 5.00", gotFallback.SpendUSD)
	}
}
