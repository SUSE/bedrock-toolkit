package account

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	ltypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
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
