package account

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestTagUpdate(t *testing.T) {
	have := map[string]string{"bedrock-admin:id": "acme", "org": "x", "pcw_ignore": "0"}
	cases := map[string]struct {
		have, want, merged map[string]string
		details            []string
	}{
		"nothing wanted": {have: have},
		"already set":    {have: have, want: map[string]string{"org": "x"}},
		"missing and changed, others kept": {have: have, want: map[string]string{"pcw_ignore": "1", "team": "qe"},
			merged:  map[string]string{"bedrock-admin:id": "acme", "org": "x", "pcw_ignore": "1", "team": "qe"},
			details: []string{`tag pcw_ignore "0" → "1"`, "tag team missing"}},
		"existing empty value": {have: map[string]string{"pcw_ignore": ""}, want: map[string]string{"pcw_ignore": "1"},
			merged: map[string]string{"pcw_ignore": "1"}, details: []string{`tag pcw_ignore "" → "1"`}},
		"untagged bucket": {want: map[string]string{"pcw_ignore": "1"},
			merged: map[string]string{"pcw_ignore": "1"}, details: []string{"tag pcw_ignore missing"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			merged, d := tagUpdate(tc.have, tc.want)
			if !maps.Equal(merged, tc.merged) || (merged == nil) != (tc.merged == nil) || !slices.Equal(d, tc.details) {
				t.Fatalf("got %v %q, want %v %q", merged, d, tc.merged, tc.details)
			}
		})
	}
	if have["pcw_ignore"] != "0" {
		t.Fatal("tagUpdate changed its input")
	}
}

func TestQuotaStatus(t *testing.T) {
	refs := []exportRef{
		{name: "bedrock-cur-team2", id: "team2", region: "us-east-1"},
		{name: "bedrock-cur-team1", id: "team1", region: "us-east-1"},
		{name: "bedrock-cur-eu", id: "eu", region: "eu-central-1"},
		{name: "bedrock-cur-gone", id: "gone", region: "us-east-1"},
		{name: "finance", region: "us-east-1"},
	}
	live := []string{"team1", "team2", "eu", "team6"}
	const full = "the account already has 5 cost exports, the most AWS allows; "
	for _, tc := range []struct {
		name, region, want string
	}{
		{"same region first", "us-east-1",
			full + "read another setup's instead: set cost_export.shared_with: team1 in the file (setups with an export: team1 (us-east-1), team2 (us-east-1), eu (eu-central-1))"},
		{"one in region, others listed", "eu-central-1",
			full + "read another setup's instead: set cost_export.shared_with: eu in the file (setups with an export: eu (eu-central-1), team1 (us-east-1), team2 (us-east-1))"},
		{"none in region: another region's", "ap-northeast-1",
			full + "read another setup's instead: set cost_export.shared_with: eu in the file (setups with an export: eu (eu-central-1), team1 (us-east-1), team2 (us-east-1))"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quotaStatus(refs, live, "team6", tc.region); got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
	// The only owner is in another region: still named, with its region.
	if got := quotaStatus([]exportRef{{id: "eu", region: "eu-central-1"}}, live, "team6", "us-east-1"); !strings.HasSuffix(got, "shared_with: eu in the file (setups with an export: eu (eu-central-1))") {
		t.Fatalf("got %q", got)
	}
	// An untagged export, a removed setup's export and this setup's own tag are never suggested.
	got := quotaStatus([]exportRef{{id: "team6", region: "us-east-1"}, {id: "gone", region: "us-east-1"}, {region: "us-east-1"}}, live, "team6", "us-east-1")
	if !strings.HasSuffix(got, "none belongs to a bedrock-admin setup to share, so delete one you don't need") {
		t.Fatalf("got %q", got)
	}
}
