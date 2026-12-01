package admincli

import (
	"strings"
	"testing"

	"github.com/SUSE/bedrock-toolkit/internal/config"
)

func TestReportSentSaysWhetherEmailsLeave(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name string
		set  *bool
		want string
	}{
		{"unset", nil, "with each user's email; set include_emails: false under report: to send counts only"},
		{"true", &on, "with each user's email; set include_emails: false"},
		{"false", &off, "(counts only, as include_emails is false)"},
	} {
		got := reportSent(config.Report{Bucket: "bedrock-reports-111122223333", IncludeEmails: tc.set}, "111122223333/dev.json")
		if !strings.HasPrefix(got, "Sent the central report to s3://bedrock-reports-111122223333/111122223333/dev.json (") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}
