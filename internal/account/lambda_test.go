package account

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	ltypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
)

func TestScheduleID(t *testing.T) {
	desc := fmt.Sprintf("Runs bedrock-monthly-unpause at 06:00 UTC on the 1st (%s%s)", scheduleIDPrefix, "e2e")
	for in, want := range map[string]string{desc: "e2e", "made by hand": "", "": "", "bedrock-admin:id=x": "x"} {
		if got := ScheduleID(in); got != want {
			t.Errorf("ScheduleID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEnvChange(t *testing.T) {
	base := map[string]string{EnvID: "x", EnvSnapshotBucket: "b"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for _, c := range []struct {
		have, want map[string]string
		out        string
	}{
		{base, with(), ""},
		{base, with(EnvReportSetup, "{}"), "turn on the central report"},
		{with(EnvReportSetup, "{}"), base, "turn off the central report"},
		{with(EnvReportSetup, "{}"), with(EnvReportSetup, `{"version":"2"}`), "update the central report settings"},
		{with(EnvReportSetup, `{"version":"1"}`), with(EnvReportSetup, `{"include_emails":true}`),
			"update the central report settings: now with users' emails"},
		{with(EnvReportSetup, `{"include_emails":true}`), with(EnvReportSetup, `{"include_emails":false}`),
			"update the central report settings"},
		{with(EnvID, "y"), with(EnvReportSetup, "{}"), "settings changed outside the file"},
		{base, with(EnvVersion, "v2.1.0"), "record bedrock-admin v2.1.0"},
		{with(EnvVersion, "v2.0.0"), with(EnvVersion, "v2.1.0"), "record bedrock-admin v2.1.0"},
		{with(EnvVersion, "v2.0.0"), base, "settings changed outside the file"},
		{with(EnvVersion, "v2.0.0", EnvReportSetup, `{"version":"v2.0.0"}`), with(EnvVersion, "v2.1.0", EnvReportSetup, `{"version":"v2.1.0"}`),
			"update the central report settings"},
		{base, with(EnvDataRetention, `{"mode":"unmanaged"}`), "record data_retention: unmanaged"},
		{with(EnvDataRetention, `{"mode":"unmanaged"}`), base, "record data_retention: none in every region"},
		{base, with(EnvVersion, "v2.1.0", EnvDataRetention, `{"regions":["us-east-1"]}`),
			"record bedrock-admin v2.1.0; record data_retention: none in us-east-1"},
		// Same applied_by identity/arn/version with a newer applied_at stays idempotent.
		{with(EnvReportSetup, `{"id":"x","include_emails":true,"applied_by":[{"identity":"a@example.com","arn":"arn:aws:iam::111122223333:role/R","applied_at":"2026-12-21T09:00:00Z","version":"v2.7.1"}]}`),
			with(EnvReportSetup, `{"id":"x","include_emails":true,"applied_by":[{"identity":"a@example.com","arn":"arn:aws:iam::111122223333:role/R","applied_at":"2026-12-21T10:00:00Z","version":"v2.7.1"}]}`),
			""},
		// A different caller in applied_by triggers an update.
		{with(EnvReportSetup, `{"id":"x","include_emails":true,"applied_by":[{"identity":"a@example.com","arn":"arn:aws:iam::111122223333:role/R","applied_at":"2026-12-21T09:00:00Z","version":"v2.7.1"}]}`),
			with(EnvReportSetup, `{"id":"x","include_emails":true,"applied_by":[{"identity":"b@example.com","arn":"arn:aws:iam::111122223333:role/R","applied_at":"2026-12-21T10:00:00Z","version":"v2.7.1"},{"identity":"a@example.com","arn":"arn:aws:iam::111122223333:role/R","applied_at":"2026-12-21T09:00:00Z","version":"v2.7.1"}]}`),
			"update the central report settings"},
	} {
		if got := envChange(c.have, c.want); got != c.out {
			t.Errorf("envChange(%v, %v) = %q, want %q", c.have, c.want, got, c.out)
		}
	}
}

type fnConfig string

func (f fnConfig) GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error) {
	return &lambda.GetFunctionConfigurationOutput{Environment: &ltypes.EnvironmentResponse{Variables: map[string]string{EnvReportSetup: string(f)}}}, nil
}

func TestDeployedReportEmails(t *testing.T) {
	for setup, want := range map[string]*bool{
		`{"bucket":"b","bucket_region":"us-east-1"}`:                        nil, // before the default: upgrades to on
		`{"bucket":"b","bucket_region":"us-east-1","include_emails":true}`:  nil,
		`{"bucket":"b","bucket_region":"us-east-1","include_emails":false}`: aws.Bool(false),
	} {
		r, err := DeployedReport(context.Background(), fnConfig(setup), "x")
		if err != nil || r.Bucket != "b" || r.Region != "us-east-1" || (r.IncludeEmails == nil) != (want == nil) ||
			(want != nil && *r.IncludeEmails != *want) {
			t.Errorf("%s: %+v, %v", setup, r, err)
		}
	}
}

type fnEnv map[string]string

func (f fnEnv) GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error) {
	return &lambda.GetFunctionConfigurationOutput{Environment: &ltypes.EnvironmentResponse{Variables: f}}, nil
}

func TestDeployedDataRetention(t *testing.T) {
	for v, want := range map[string]string{
		"":                          "none in every region",
		`{"mode":"unmanaged"}`:      "unmanaged",
		`{"regions":["us-east-1"]}`: "none in us-east-1",
	} {
		d, err := DeployedDataRetention(context.Background(), fnEnv{EnvDataRetention: v}, "x")
		if err != nil || d.Summary() != want {
			t.Errorf("%q: %+v (%s), %v", v, d, d.Summary(), err)
		}
	}
}

// AWS caps total Lambda environment variables at 4096 bytes. Guard that a large user list with
// per-user overrides, 5 admin_roles, and 5 applied_by entries stays well under 4 KB because
// neither the config snapshot nor per-user lists nor baseline_models go into REPORT_SETUP.
func TestLambdaEnvStaysUnder4KBForLargeUserList(t *testing.T) {
	limit := 450.0
	pauseAt := 90
	alerts := []int{50, 75, 90}
	users := make([]config.User, 100)
	for i := range users {
		users[i] = config.User{
			Email:                  fmt.Sprintf("engineer-%03d@example.com", i),
			LimitUSD:               &limit,
			PauseAtPercent:         &pauseAt,
			AlertAtPercent:         &alerts,
			Notify:                 fmt.Sprintf("lead-%03d@example.com", i),
			AdditionalNotifyEmails: []string{"finance@example.com", "ops@example.com"},
		}
	}
	cfg := &config.Config{
		ID: "largeorg", DisplayID: "large-org", Account: "111122223333", Region: "us-east-1", Product: "platform",
		Models: []string{
			"eu.anthropic.claude-sonnet-4-5-20250929-v1:0",
			"eu.anthropic.claude-haiku-4-5-20251001-v1:0",
			"eu.anthropic.claude-opus-4-5-20251101-v1:0",
		},
		CostExport: config.CostExport{
			Bucket:         "bedrock-cur-111122223333-largeorg",
			SnapshotPrefix: "bedrock-admin/snapshots-largeorg",
		},
		Report: config.Report{Bucket: "bedrock-reports-999988887777", Region: "us-east-1"},
		Users:  users,
	}
	adminRoles := make([]string, 5)
	appliedBy := make([]fleet.Applier, 5)
	for i := 0; i < 5; i++ {
		arn := fmt.Sprintf("arn:aws:iam::111122223333:role/AWSReservedSSO_AWSAdministratorAccess_%016d", i)
		adminRoles[i] = arn
		appliedBy[i] = fleet.Applier{
			Identity:  fmt.Sprintf("admin-%d@example.com", i),
			ARN:       arn,
			AppliedAt: time.Date(2026, 5, 1, i, 0, 0, 0, time.UTC),
			Version:   "v2.7.1",
		}
	}
	e := &Env{Cfg: cfg, C: &awsx.Clients{Account: "111122223333"}, Version: "v2.7.1"}
	env := e.lambdaEnvWith(adminRoles, appliedBy)
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) >= 4096 {
		t.Fatalf("Lambda env vars payload is %d bytes (AWS limit is 4096): %s", len(b), b)
	}
	rs := env[EnvReportSetup]
	for _, forbidden := range []string{"baseline_models", "engineer-000@example.com", "lead-000@example.com", "config"} {
		if strings.Contains(rs, forbidden) {
			t.Errorf("REPORT_SETUP must not contain %q: %s", forbidden, rs)
		}
	}
}
