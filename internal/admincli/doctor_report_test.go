package admincli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	ltypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schtypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/aws/smithy-go"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

type fakeReportInspector struct {
	fn           *lambda.GetFunctionOutput
	fnErr        error
	sched        *scheduler.GetScheduleOutput
	schedErr     error
	pol          *iam.GetRolePolicyOutput
	polErr       error
	streams      *cloudwatchlogs.DescribeLogStreamsOutput
	streamsErr   error
	streamsInput *cloudwatchlogs.DescribeLogStreamsInput
	logs         *cloudwatchlogs.FilterLogEventsOutput
	logPages     []*cloudwatchlogs.FilterLogEventsOutput
	logInputs    []*cloudwatchlogs.FilterLogEventsInput
	logsErr      error
}

func (f *fakeReportInspector) GetFunction(context.Context, *lambda.GetFunctionInput, ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return f.fn, f.fnErr
}

func (f *fakeReportInspector) GetSchedule(context.Context, *scheduler.GetScheduleInput, ...func(*scheduler.Options)) (*scheduler.GetScheduleOutput, error) {
	return f.sched, f.schedErr
}

func (f *fakeReportInspector) GetRolePolicy(context.Context, *iam.GetRolePolicyInput, ...func(*iam.Options)) (*iam.GetRolePolicyOutput, error) {
	return f.pol, f.polErr
}

func (f *fakeReportInspector) DescribeLogStreams(_ context.Context, in *cloudwatchlogs.DescribeLogStreamsInput, _ ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogStreamsOutput, error) {
	f.streamsInput = in
	return f.streams, f.streamsErr
}

func (f *fakeReportInspector) FilterLogEvents(_ context.Context, in *cloudwatchlogs.FilterLogEventsInput, _ ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.FilterLogEventsOutput, error) {
	f.logInputs = append(f.logInputs, in)
	if f.logsErr != nil {
		return nil, f.logsErr
	}
	if len(f.logPages) > 0 {
		idx := len(f.logInputs) - 1
		if idx >= len(f.logPages) {
			return &cloudwatchlogs.FilterLogEventsOutput{}, nil
		}
		return f.logPages[idx], nil
	}
	return f.logs, nil
}

func apiErr(code, msg string) error {
	return &smithy.GenericAPIError{Code: code, Message: msg}
}

func testReportConfig() *config.Config {
	return &config.Config{
		ID:     "acme",
		Region: "eu-central-1",
		Report: config.Report{Bucket: "central-fleet", Region: "us-east-1"},
	}
}

func healthyInspector(cfg *config.Config, acct string, now time.Time) *fakeReportInspector {
	setupBytes, _ := json.Marshal(fleet.Setup{
		ID:           cfg.ID,
		Bucket:       cfg.Report.Bucket,
		BucketRegion: cfg.Report.Region,
	})
	doc := policy.LambdaPermissions(cfg.Region, acct, cfg.ID, "cur-bucket", "snap", "cur/bedrock-cur-acme", cfg.Report.Bucket)
	return &fakeReportInspector{
		fn: &lambda.GetFunctionOutput{
			Configuration: &ltypes.FunctionConfiguration{
				Environment: &ltypes.EnvironmentResponse{
					Variables: map[string]string{account.EnvReportSetup: string(setupBytes)},
				},
			},
		},
		sched: &scheduler.GetScheduleOutput{
			State:  schtypes.ScheduleStateEnabled,
			Target: &schtypes.Target{Arn: aws.String(policy.LambdaArn(cfg.Region, acct, cfg.ID))},
		},
		pol: &iam.GetRolePolicyOutput{
			PolicyDocument: aws.String(url.QueryEscape(doc)),
		},
		streams: &cloudwatchlogs.DescribeLogStreamsOutput{
			LogStreams: []cwtypes.LogStream{
				{
					LogStreamName:      aws.String("2026/10/08/[$LATEST]abc"),
					LastEventTimestamp: aws.Int64(now.Add(-3 * time.Hour).UnixMilli()),
				},
			},
		},
		logs: &cloudwatchlogs.FilterLogEventsOutput{
			Events: []cwtypes.FilteredLogEvent{
				{
					Timestamp: aws.Int64(now.Add(-3 * time.Hour).UnixMilli()),
					Message:   aws.String("2026/10/08 07:00:12 sent s3://central-fleet/111122223333/acme.json (4 users)"),
				},
			},
		},
	}
}

func checkByName(t *testing.T, checks []Check, name string) Check {
	t.Helper()
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("check %q not found in %+v", name, checks)
	return Check{}
}

func TestCentralReportChecksAllHealthy(t *testing.T) {
	now := time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC)
	cfg := testReportConfig()
	insp := healthyInspector(cfg, "111122223333", now)

	checks := centralReportChecks(context.Background(), cfg, "111122223333", insp, now)
	if len(checks) != 4 {
		t.Fatalf("got %d checks, want 4", len(checks))
	}
	for _, c := range checks {
		if !c.OK || c.Warn {
			t.Errorf("check %q = %+v, want OK without warning", c.Name, c)
		}
	}
	up := checkByName(t, checks, "central report upload")
	if !strings.Contains(up.Detail, "last upload 2026-10-08 07:00 UTC") {
		t.Errorf("unexpected upload detail: %q", up.Detail)
	}
}

func TestCentralReportConfigMissingRegion(t *testing.T) {
	now := time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC)
	cfg := testReportConfig()
	cfg.Report.Region = ""

	checks := centralReportChecks(context.Background(), cfg, "111122223333", &fakeReportInspector{}, now)
	if len(checks) != 1 {
		t.Fatalf("got %d checks, want 1", len(checks))
	}
	if checks[0].OK || !strings.Contains(checks[0].Fix, "report.region") || !strings.Contains(checks[0].Fix, "bedrock-admin apply") {
		t.Errorf("unexpected config check: %+v", checks[0])
	}
}

func TestCentralReportLambdaFailures(t *testing.T) {
	now := time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC)
	cfg := testReportConfig()

	t.Run("not deployed", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.fnErr = apiErr("ResourceNotFoundException", "Function not found")
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report lambda")
		if ch.OK || !strings.Contains(ch.Detail, "not deployed") || !strings.Contains(ch.Fix, "bedrock-admin apply") {
			t.Errorf("unexpected check: %+v", ch)
		}
	})

	t.Run("bucket mismatch", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		bad, _ := json.Marshal(fleet.Setup{ID: cfg.ID, Bucket: "old-bucket", BucketRegion: "eu-west-1"})
		insp.fn.Configuration.Environment.Variables[account.EnvReportSetup] = string(bad)
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report lambda")
		if ch.OK || !strings.Contains(ch.Detail, "old-bucket") || !strings.Contains(ch.Fix, "bedrock-admin apply") {
			t.Errorf("unexpected check: %+v", ch)
		}
	})

	t.Run("schedule disabled", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.sched.State = schtypes.ScheduleStateDisabled
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report lambda")
		if ch.OK || !strings.Contains(ch.Detail, "DISABLED") || !strings.Contains(ch.Fix, "bedrock-admin apply") {
			t.Errorf("unexpected check: %+v", ch)
		}
	})

	t.Run("schedule missing", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.schedErr = apiErr("ResourceNotFoundException", "Schedule not found")
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report lambda")
		if ch.OK || !strings.Contains(ch.Detail, "not found") || !strings.Contains(ch.Fix, "bedrock-admin apply") {
			t.Errorf("unexpected check: %+v", ch)
		}
	})
}

func TestCentralReportRoleCheck(t *testing.T) {
	now := time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC)
	cfg := testReportConfig()

	t.Run("missing central put permission", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		noReport := policy.LambdaPermissions(cfg.Region, "111122223333", cfg.ID, "cur-bucket", "snap", "cur/bedrock-cur-acme", "")
		insp.pol.PolicyDocument = aws.String(noReport)
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report role")
		if ch.OK || !strings.Contains(ch.Detail, "does not allow s3:PutObject") || !strings.Contains(ch.Fix, "bedrock-admin apply") {
			t.Errorf("unexpected check: %+v", ch)
		}
	})

	t.Run("access denied skips with warning", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.polErr = apiErr("AccessDenied", "not allowed")
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report role")
		if !ch.OK || !ch.Warn || !strings.Contains(ch.Detail, "skipped") {
			t.Errorf("expected skipped warning, got: %+v", ch)
		}
	})
}

func TestCentralReportUploadLogs(t *testing.T) {
	now := time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC)
	cfg := testReportConfig()

	t.Run("no runs yet warns", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.logs = &cloudwatchlogs.FilterLogEventsOutput{}
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if !ch.OK || !ch.Warn || !strings.Contains(ch.Detail, "first daily run") {
			t.Errorf("expected new-setup warning, got: %+v", ch)
		}
	})

	t.Run("no log group yet warns", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.logsErr = apiErr("ResourceNotFoundException", "The specified log group does not exist")
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if !ch.OK || !ch.Warn || !strings.Contains(ch.Detail, "first daily run") {
			t.Errorf("expected new-setup warning, got: %+v", ch)
		}
	})

	t.Run("logs access denied skips with warning", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.logsErr = apiErr("AccessDeniedException", "not authorized")
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if !ch.OK || !ch.Warn || !strings.Contains(ch.Detail, "skipped") {
			t.Errorf("expected skipped warning, got: %+v", ch)
		}
	})

	t.Run("access denied upload error fails with org/accounts fix", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.logs.Events = []cwtypes.FilteredLogEvent{
			{
				Timestamp: aws.Int64(now.Add(-2 * time.Hour).UnixMilli()),
				Message:   aws.String(`{"errorMessage":"sending report: operation error S3: PutObject, StatusCode: 403, AccessDenied: Access Denied","errorType":"errorString"}`),
			},
		}
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if ch.OK || !strings.Contains(ch.Detail, "AccessDenied") || !strings.Contains(ch.Fix, "bedrock-fleet init --accounts") {
			t.Errorf("unexpected check: %+v", ch)
		}
	})

	t.Run("no such bucket fails with report.bucket fix", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.logs.Events = []cwtypes.FilteredLogEvent{
			{
				Timestamp: aws.Int64(now.Add(-2 * time.Hour).UnixMilli()),
				Message:   aws.String(`{"errorMessage":"operation error S3: PutObject, StatusCode: 404, NoSuchBucket: The specified bucket does not exist","errorType":"errorString"}`),
			},
		}
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if ch.OK || !strings.Contains(ch.Detail, "NoSuchBucket") || !strings.Contains(ch.Fix, "report.bucket") {
			t.Errorf("unexpected check: %+v", ch)
		}
	})

	t.Run("wrong region fails with report.region fix", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.logs.Events = []cwtypes.FilteredLogEvent{
			{
				Timestamp: aws.Int64(now.Add(-2 * time.Hour).UnixMilli()),
				Message:   aws.String(`{"errorMessage":"operation error S3: PutObject, StatusCode: 301, PermanentRedirect: The bucket you are attempting to access must be addressed using the specified endpoint.","errorType":"errorString"}`),
			},
		}
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if ch.OK || !strings.Contains(ch.Detail, "PermanentRedirect") || !strings.Contains(ch.Fix, "report.region") {
			t.Errorf("unexpected check: %+v", ch)
		}
	})

	t.Run("newer error after earlier success fails and notes last upload", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.logs.Events = []cwtypes.FilteredLogEvent{
			{
				Timestamp: aws.Int64(now.Add(-27 * time.Hour).UnixMilli()),
				Message:   aws.String("2026/10/07 07:00:12 sent s3://central-fleet/111122223333/acme.json (4 users)"),
			},
			{
				Timestamp: aws.Int64(now.Add(-3 * time.Hour).UnixMilli()),
				Message:   aws.String(`{"errorMessage":"operation error S3: PutObject, AccessDenied","errorType":"errorString"}`),
			},
		}
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if ch.OK || !strings.Contains(ch.Detail, "last upload 2026-10-07 07:00 UTC") {
			t.Errorf("unexpected check: %+v", ch)
		}
	})

	t.Run("stale upload over 48h warns", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.logs.Events = []cwtypes.FilteredLogEvent{
			{
				Timestamp: aws.Int64(now.Add(-72 * time.Hour).UnixMilli()),
				Message:   aws.String("2026/10/05 07:00:12 sent s3://central-fleet/111122223333/acme.json (4 users)"),
			},
		}
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if !ch.OK || !ch.Warn || !strings.Contains(ch.Fix, "48h") {
			t.Errorf("expected stale upload warning, got: %+v", ch)
		}
	})

	t.Run("uses newest streams and paginates so newest upload wins", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.streams = &cloudwatchlogs.DescribeLogStreamsOutput{
			LogStreams: []cwtypes.LogStream{
				{LogStreamName: aws.String("2026/10/08/[$LATEST]newest"), LastEventTimestamp: aws.Int64(now.Add(-3 * time.Hour).UnixMilli())},
				{LogStreamName: aws.String("2026/10/06/[$LATEST]older"), LastEventTimestamp: aws.Int64(now.Add(-51 * time.Hour).UnixMilli())},
				{LogStreamName: aws.String("2026/09/20/[$LATEST]too-old"), LastEventTimestamp: aws.Int64(now.Add(-18 * 24 * time.Hour).UnixMilli())},
			},
		}
		insp.logs = nil
		insp.logPages = []*cloudwatchlogs.FilterLogEventsOutput{
			{
				Events: []cwtypes.FilteredLogEvent{
					{
						Timestamp: aws.Int64(now.Add(-51 * time.Hour).UnixMilli()),
						Message:   aws.String("2026/10/06 07:00:12 sent s3://central-fleet/111122223333/acme.json (4 users)"),
					},
				},
				NextToken: aws.String("page-2"),
			},
			{
				Events: []cwtypes.FilteredLogEvent{
					{
						Timestamp: aws.Int64(now.Add(-3 * time.Hour).UnixMilli()),
						Message:   aws.String("2026/10/08 07:00:12 sent s3://central-fleet/111122223333/acme.json (4 users)"),
					},
				},
			},
		}
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if !ch.OK || ch.Warn {
			t.Fatalf("expected OK without warning, got: %+v", ch)
		}
		if !strings.Contains(ch.Detail, "last upload 2026-10-08 07:00 UTC") {
			t.Errorf("expected newest upload timestamp, got: %q", ch.Detail)
		}
		if insp.streamsInput == nil || insp.streamsInput.OrderBy != cwtypes.OrderByLastEventTime || !aws.ToBool(insp.streamsInput.Descending) {
			t.Errorf("expected DescribeLogStreams descending by LastEventTime, got: %+v", insp.streamsInput)
		}
		if len(insp.logInputs) != 2 {
			t.Fatalf("expected 2 FilterLogEvents pages, got %d", len(insp.logInputs))
		}
		wantStreams := []string{"2026/10/08/[$LATEST]newest", "2026/10/06/[$LATEST]older"}
		if strings.Join(insp.logInputs[0].LogStreamNames, ",") != strings.Join(wantStreams, ",") {
			t.Errorf("LogStreamNames = %v, want %v", insp.logInputs[0].LogStreamNames, wantStreams)
		}
	})

	t.Run("falls back to FilterLogEvents when DescribeLogStreams is denied", func(t *testing.T) {
		insp := healthyInspector(cfg, "111122223333", now)
		insp.streamsErr = apiErr("AccessDeniedException", "not authorized for DescribeLogStreams")
		ch := checkByName(t, centralReportChecks(context.Background(), cfg, "111122223333", insp, now), "central report upload")
		if !ch.OK || ch.Warn || !strings.Contains(ch.Detail, "last upload 2026-10-08 07:00 UTC") {
			t.Errorf("expected fallback to succeed, got: %+v", ch)
		}
		if len(insp.logInputs) != 1 || len(insp.logInputs[0].LogStreamNames) != 0 {
			t.Errorf("expected unfiltered FilterLogEvents fallback, got: %+v", insp.logInputs)
		}
	})
}

func TestCentralReportOffCheck(t *testing.T) {
	t.Run("without shared_with", func(t *testing.T) {
		cfg := &config.Config{ID: "acme", Region: "us-east-1", Path: "bedrock-acme.yaml"}
		ch := centralReportOffCheck(cfg)
		if ch.Name != "central report" || !ch.OK || ch.Warn {
			t.Fatalf("unexpected check metadata: %+v", ch)
		}
		if !strings.Contains(ch.Detail, "off (no report: in bedrock-acme.yaml)") ||
			!strings.Contains(ch.Detail, "fleet view won't show this setup") {
			t.Errorf("unexpected detail: %q", ch.Detail)
		}
		if strings.Contains(ch.Detail, "cost export") {
			t.Errorf("should not mention cost export without shared_with: %q", ch.Detail)
		}
		if !strings.Contains(ch.Fix, "bedrock-admin configure -f bedrock-acme.yaml --report-bucket <bucket> --report-region <region>") ||
			!strings.Contains(ch.Fix, "bedrock-admin apply") {
			t.Errorf("unexpected fix: %q", ch.Fix)
		}

		var buf bytes.Buffer
		if err := cli.PrintChecks(&buf, []Check{ch}, false, false); err != nil {
			t.Fatalf("PrintChecks failed: %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, "ok    central report:") || !strings.Contains(out, "      fix: ") || !strings.Contains(out, "\nAll checks passed.\n") {
			t.Errorf("unexpected rendered output:\n%s", out)
		}
		if strings.Contains(out, "warning") {
			t.Errorf("should not emit warning summary:\n%s", out)
		}
	})

	t.Run("with cost_export.shared_with", func(t *testing.T) {
		cfg := &config.Config{
			ID:         "team6",
			Region:     "us-east-1",
			CostExport: config.CostExport{SharedWith: "team1"},
		}
		ch := centralReportOffCheck(cfg)
		if ch.Name != "central report" || !ch.OK || ch.Warn {
			t.Fatalf("unexpected check metadata: %+v", ch)
		}
		if !strings.Contains(ch.Detail, "off (no report: in bedrock.yaml)") ||
			!strings.Contains(ch.Detail, "sharing team1's cost export doesn't share its central report") {
			t.Errorf("unexpected detail: %q", ch.Detail)
		}
		if !strings.Contains(ch.Fix, "bedrock-admin configure -f bedrock.yaml --report-bucket <bucket> --report-region <region>") ||
			!strings.Contains(ch.Fix, "bedrock-admin apply") {
			t.Errorf("unexpected fix: %q", ch.Fix)
		}
	})
}
