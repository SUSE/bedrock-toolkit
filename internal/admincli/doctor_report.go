package admincli

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schtypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

const (
	reportLogLookback   = 7 * 24 * time.Hour
	reportLogMaxStreams = 10
	reportLogMaxPages   = 20
	reportStaleAfter    = 48 * time.Hour
)

type reportInspector interface {
	GetFunction(ctx context.Context, params *lambda.GetFunctionInput, optFns ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error)
	GetSchedule(ctx context.Context, params *scheduler.GetScheduleInput, optFns ...func(*scheduler.Options)) (*scheduler.GetScheduleOutput, error)
	GetRolePolicy(ctx context.Context, params *iam.GetRolePolicyInput, optFns ...func(*iam.Options)) (*iam.GetRolePolicyOutput, error)
	DescribeLogStreams(ctx context.Context, params *cloudwatchlogs.DescribeLogStreamsInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogStreamsOutput, error)
	FilterLogEvents(ctx context.Context, params *cloudwatchlogs.FilterLogEventsInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.FilterLogEventsOutput, error)
}

type awsReportInspector struct{ c *awsx.Clients }

func (i awsReportInspector) GetFunction(ctx context.Context, params *lambda.GetFunctionInput, optFns ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return i.c.Lambda.GetFunction(ctx, params, optFns...)
}

func (i awsReportInspector) GetSchedule(ctx context.Context, params *scheduler.GetScheduleInput, optFns ...func(*scheduler.Options)) (*scheduler.GetScheduleOutput, error) {
	return i.c.Scheduler.GetSchedule(ctx, params, optFns...)
}

func (i awsReportInspector) GetRolePolicy(ctx context.Context, params *iam.GetRolePolicyInput, optFns ...func(*iam.Options)) (*iam.GetRolePolicyOutput, error) {
	return i.c.IAM.GetRolePolicy(ctx, params, optFns...)
}

func (i awsReportInspector) DescribeLogStreams(ctx context.Context, params *cloudwatchlogs.DescribeLogStreamsInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogStreamsOutput, error) {
	return i.c.Logs.DescribeLogStreams(ctx, params, optFns...)
}

func (i awsReportInspector) FilterLogEvents(ctx context.Context, params *cloudwatchlogs.FilterLogEventsInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.FilterLogEventsOutput, error) {
	return i.c.Logs.FilterLogEvents(ctx, params, optFns...)
}

// centralReportOffCheck emits an informational OK check when report: is not configured so
// setup admins see why the setup won't appear in the fleet view without failing or warning.
func centralReportOffCheck(cfg *config.Config) Check {
	file := cfg.Path
	if file == "" {
		file = "bedrock.yaml"
	}
	detail := fmt.Sprintf("off (no report: in %s); the fleet view won't show this setup", file)
	if cfg.CostExport.SharedWith != "" {
		detail = fmt.Sprintf("off (no report: in %s); sharing %s's cost export doesn't share its central report, so the fleet view won't show this setup",
			file, cfg.CostExport.SharedWith)
	}
	return Check{
		Name:   "central report",
		OK:     true,
		Detail: detail,
		Fix:    fmt.Sprintf("to enable, run bedrock-admin configure -f %s --report-bucket <bucket> --report-region <region>, then bedrock-admin apply", file),
	}
}

// centralReportChecks runs read-only checks for central fleet reporting when report: is configured.
func centralReportChecks(ctx context.Context, cfg *config.Config, accountID string, insp reportInspector, now time.Time) []Check {
	cfgCheck := centralReportConfigCheck(cfg)
	if !cfgCheck.OK {
		return []Check{cfgCheck}
	}
	return []Check{
		cfgCheck,
		centralReportLambdaCheck(ctx, cfg, accountID, insp),
		centralReportRoleCheck(ctx, cfg, accountID, insp),
		centralReportUploadCheck(ctx, cfg, accountID, insp, now),
	}
}

func centralReportConfigCheck(cfg *config.Config) Check {
	ch := Check{Name: "central report config"}
	if cfg.Report.Bucket == "" {
		ch.Detail = "report.bucket is not set in bedrock.yaml"
		ch.Fix = "set report.bucket and report.region in bedrock.yaml, then run bedrock-admin apply"
		return ch
	}
	if cfg.Report.Region == "" {
		ch.Detail = fmt.Sprintf("report.region is not set for s3://%s in bedrock.yaml", cfg.Report.Bucket)
		ch.Fix = fmt.Sprintf("set report.region to the region of s3://%s in bedrock.yaml, then run bedrock-admin apply", cfg.Report.Bucket)
		return ch
	}
	ch.OK = true
	ch.Detail = fmt.Sprintf("s3://%s (%s)", cfg.Report.Bucket, cfg.Report.Region)
	return ch
}

func centralReportLambdaCheck(ctx context.Context, cfg *config.Config, accountID string, insp reportInspector) Check {
	ch := Check{Name: "central report lambda"}
	fnName := policy.LambdaName(cfg.ID)
	gotFn, err := insp.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(fnName)})
	if err != nil {
		if awsx.IsAccessDenied(err) {
			ch.OK, ch.Warn = true, true
			ch.Detail = fmt.Sprintf("skipped: missing lambda:GetFunction permission for %s", fnName)
			return ch
		}
		if awsx.IsNotFound(err) {
			ch.Detail = fmt.Sprintf("Lambda %s is not deployed", fnName)
			ch.Fix = "run bedrock-admin apply to deploy the daily Lambda"
			return ch
		}
		ch.Detail = fmt.Sprintf("reading Lambda %s: %v", fnName, err)
		ch.Fix = "check Lambda permissions and run bedrock-admin apply"
		return ch
	}
	var raw string
	if gotFn != nil && gotFn.Configuration != nil && gotFn.Configuration.Environment != nil {
		raw = gotFn.Configuration.Environment.Variables[account.EnvReportSetup]
	}
	if raw == "" {
		ch.Detail = fmt.Sprintf("Lambda %s has no %s setting (central reporting is off on the deployed Lambda)", fnName, account.EnvReportSetup)
		ch.Fix = "run bedrock-admin apply to update the Lambda's report settings"
		return ch
	}
	var setup fleet.Setup
	if err := json.Unmarshal([]byte(raw), &setup); err != nil {
		ch.Detail = fmt.Sprintf("Lambda %s %s is not valid JSON: %v", fnName, account.EnvReportSetup, err)
		ch.Fix = "run bedrock-admin apply to repair the Lambda's report settings"
		return ch
	}
	if setup.Bucket != cfg.Report.Bucket || setup.BucketRegion != cfg.Report.Region {
		ch.Detail = fmt.Sprintf("Lambda %s reports to s3://%s (%s), but bedrock.yaml has s3://%s (%s)",
			fnName, setup.Bucket, setup.BucketRegion, cfg.Report.Bucket, cfg.Report.Region)
		ch.Fix = "run bedrock-admin apply to update the Lambda's report settings"
		return ch
	}

	schedName := policy.DailyScheduleName(cfg.ID)
	gotSched, err := insp.GetSchedule(ctx, &scheduler.GetScheduleInput{Name: aws.String(schedName)})
	if err != nil {
		if awsx.IsAccessDenied(err) {
			ch.OK, ch.Warn = true, true
			ch.Detail = fmt.Sprintf("Lambda %s matches config; skipped schedule check (missing scheduler:GetSchedule permission for %s)", fnName, schedName)
			return ch
		}
		if awsx.IsNotFound(err) {
			ch.Detail = fmt.Sprintf("daily schedule %s is not found", schedName)
			ch.Fix = "run bedrock-admin apply to create the daily schedule"
			return ch
		}
		ch.Detail = fmt.Sprintf("reading daily schedule %s: %v", schedName, err)
		ch.Fix = "check EventBridge Scheduler permissions and run bedrock-admin apply"
		return ch
	}
	if gotSched.State != schtypes.ScheduleStateEnabled {
		ch.Detail = fmt.Sprintf("daily schedule %s is %s (expected ENABLED)", schedName, gotSched.State)
		ch.Fix = "run bedrock-admin apply to enable the daily schedule"
		return ch
	}
	wantArn := policy.LambdaArn(cfg.Region, accountID, cfg.ID)
	gotArn := ""
	if gotSched.Target != nil {
		gotArn = aws.ToString(gotSched.Target.Arn)
	}
	if gotArn != wantArn {
		ch.Detail = fmt.Sprintf("daily schedule %s targets %s, expected %s", schedName, gotArn, wantArn)
		ch.Fix = "run bedrock-admin apply to fix the daily schedule target"
		return ch
	}
	ch.OK = true
	ch.Detail = fmt.Sprintf("Lambda %s configured for s3://%s (%s); schedule %s enabled", fnName, cfg.Report.Bucket, cfg.Report.Region, schedName)
	return ch
}

func centralReportRoleCheck(ctx context.Context, cfg *config.Config, accountID string, insp reportInspector) Check {
	ch := Check{Name: "central report role"}
	roleName := policy.LambdaRole(cfg.ID)
	out, err := insp.GetRolePolicy(ctx, &iam.GetRolePolicyInput{
		RoleName:   aws.String(roleName),
		PolicyName: aws.String(policy.LambdaPolicy),
	})
	if err != nil {
		if awsx.IsAccessDenied(err) {
			ch.OK, ch.Warn = true, true
			ch.Detail = fmt.Sprintf("skipped: missing iam:GetRolePolicy permission for role %s", roleName)
			return ch
		}
		if awsx.IsNotFound(err) {
			ch.Detail = fmt.Sprintf("Lambda role %s or inline policy %s was not found", roleName, policy.LambdaPolicy)
			ch.Fix = "run bedrock-admin apply to create the Lambda role and policy"
			return ch
		}
		ch.Detail = fmt.Sprintf("reading Lambda role policy %s/%s: %v", roleName, policy.LambdaPolicy, err)
		ch.Fix = "check IAM permissions and run bedrock-admin apply"
		return ch
	}
	want := fmt.Sprintf("arn:aws:s3:::%s/%s/*", cfg.Report.Bucket, accountID)
	if !policy.AllowsCentralReportPut(aws.ToString(out.PolicyDocument), cfg.Report.Bucket, accountID) {
		ch.Detail = fmt.Sprintf("Lambda role %s inline policy does not allow s3:PutObject on %s", roleName, want)
		ch.Fix = "run bedrock-admin apply to update the Lambda role policy"
		return ch
	}
	ch.OK = true
	ch.Detail = fmt.Sprintf("Lambda role %s allows s3:PutObject on %s", roleName, want)
	return ch
}

func centralReportUploadCheck(ctx context.Context, cfg *config.Config, accountID string, insp reportInspector, now time.Time) Check {
	ch := Check{Name: "central report upload"}
	fnName := policy.LambdaName(cfg.ID)
	logGroup := "/aws/lambda/" + fnName
	startMs := now.Add(-reportLogLookback).UnixMilli()

	// Discover the newest log streams first so FilterLogEvents (which scans oldest-first)
	// doesn't exhaust its page budget on older days before reaching the latest run.
	var streamNames []string
	streamsOut, err := insp.DescribeLogStreams(ctx, &cloudwatchlogs.DescribeLogStreamsInput{
		LogGroupName: aws.String(logGroup),
		OrderBy:      cwtypes.OrderByLastEventTime,
		Descending:   aws.Bool(true),
		Limit:        aws.Int32(reportLogMaxStreams),
	})
	if err != nil {
		if awsx.IsNotFound(err) {
			ch.OK, ch.Warn = true, true
			ch.Detail = fmt.Sprintf("no log group %s yet; upload can't be confirmed until the first daily run (07:00 UTC)", logGroup)
			ch.Fix = "wait for the first daily run at 07:00 UTC, or run bedrock-admin apply to send an immediate report"
			return ch
		}
		if !awsx.IsAccessDenied(err) {
			ch.Detail = fmt.Sprintf("reading CloudWatch Logs %s: %v", logGroup, err)
			ch.Fix = fmt.Sprintf("check %s in CloudWatch Logs", logGroup)
			return ch
		}
		// Fall back to unfiltered FilterLogEvents when DescribeLogStreams is denied.
	} else if streamsOut != nil {
		for _, s := range streamsOut.LogStreams {
			name := aws.ToString(s.LogStreamName)
			if name == "" {
				continue
			}
			if s.LastEventTimestamp != nil && *s.LastEventTimestamp < startMs {
				continue
			}
			streamNames = append(streamNames, name)
		}
		if len(streamNames) == 0 {
			ch.OK, ch.Warn = true, true
			ch.Detail = fmt.Sprintf("no daily report run found in %s (last 7 days); upload can't be confirmed until the first daily run (07:00 UTC)", logGroup)
			ch.Fix = "wait for the daily run at 07:00 UTC, or run bedrock-admin apply to send an immediate report"
			return ch
		}
	}

	var events []cwtypes.FilteredLogEvent
	var nextToken *string
	for range reportLogMaxPages {
		out, err := insp.FilterLogEvents(ctx, &cloudwatchlogs.FilterLogEventsInput{
			LogGroupName:   aws.String(logGroup),
			LogStreamNames: streamNames,
			StartTime:      aws.Int64(startMs),
			NextToken:      nextToken,
		})
		if err != nil {
			if awsx.IsAccessDenied(err) {
				ch.OK, ch.Warn = true, true
				ch.Detail = fmt.Sprintf("skipped: missing logs:FilterLogEvents permission for %s", logGroup)
				ch.Fix = fmt.Sprintf("grant logs:FilterLogEvents on %s or inspect the logs in the CloudWatch console", logGroup)
				return ch
			}
			if awsx.IsNotFound(err) {
				ch.OK, ch.Warn = true, true
				ch.Detail = fmt.Sprintf("no log group %s yet; upload can't be confirmed until the first daily run (07:00 UTC)", logGroup)
				ch.Fix = "wait for the first daily run at 07:00 UTC, or run bedrock-admin apply to send an immediate report"
				return ch
			}
			ch.Detail = fmt.Sprintf("reading CloudWatch Logs %s: %v", logGroup, err)
			ch.Fix = fmt.Sprintf("check %s in CloudWatch Logs", logGroup)
			return ch
		}
		events = append(events, out.Events...)
		if out.NextToken == nil || aws.ToString(out.NextToken) == "" {
			break
		}
		nextToken = out.NextToken
	}

	sort.Slice(events, func(i, j int) bool {
		return aws.ToInt64(events[i].Timestamp) < aws.ToInt64(events[j].Timestamp)
	})

	successMarker := fmt.Sprintf("sent s3://%s/%s", cfg.Report.Bucket, fleet.Key(accountID, cfg.ID))
	var lastOK time.Time
	var lastErrTime time.Time
	var lastErrMsg string

	for _, ev := range events {
		msg := strings.TrimSpace(aws.ToString(ev.Message))
		if msg == "" {
			continue
		}
		ts := time.UnixMilli(aws.ToInt64(ev.Timestamp)).UTC()
		if strings.Contains(msg, successMarker) {
			lastOK = ts
			continue
		}
		if errLine, ok := extractReportLogError(msg); ok {
			lastErrTime = ts
			lastErrMsg = errLine
		}
	}

	if !lastErrTime.IsZero() && (lastOK.IsZero() || !lastErrTime.Before(lastOK)) {
		ch.Detail = fmt.Sprintf("latest run (%s) failed: %s", lastErrTime.Format("2006-01-02 15:04 UTC"), truncateLogLine(lastErrMsg, 180))
		if !lastOK.IsZero() {
			ch.Detail += fmt.Sprintf(" (last upload %s)", lastOK.Format("2006-01-02 15:04 UTC"))
		}
		ch.Fix = diagnoseReportError(lastErrMsg, cfg.Report.Bucket, cfg.Report.Region, accountID, logGroup)
		return ch
	}
	if !lastOK.IsZero() {
		age := now.Sub(lastOK).Round(time.Minute)
		if age >= time.Hour {
			age = now.Sub(lastOK).Round(time.Hour)
		}
		ch.OK = true
		ch.Detail = fmt.Sprintf("last upload %s (%s ago) to s3://%s/%s",
			lastOK.Format("2006-01-02 15:04 UTC"), age, cfg.Report.Bucket, fleet.Key(accountID, cfg.ID))
		if now.Sub(lastOK) > reportStaleAfter {
			ch.Warn = true
			ch.Fix = fmt.Sprintf("last upload is over 48h old; check the daily schedule and %s in CloudWatch Logs", logGroup)
		}
		return ch
	}
	ch.OK, ch.Warn = true, true
	ch.Detail = fmt.Sprintf("no daily report run found in %s (last 7 days); upload can't be confirmed until the first daily run (07:00 UTC)", logGroup)
	ch.Fix = "wait for the daily run at 07:00 UTC, or run bedrock-admin apply to send an immediate report"
	return ch
}

// extractReportLogError returns the error message from a Lambda log line when it represents a failure.
func extractReportLogError(msg string) (string, bool) {
	// Skip standard AWS Lambda platform lifecycle lines unless they report a timeout/error.
	if strings.HasPrefix(msg, "START RequestId:") || strings.HasPrefix(msg, "END RequestId:") ||
		strings.HasPrefix(msg, "REPORT RequestId:") || strings.HasPrefix(msg, "INIT_START ") {
		return "", false
	}
	if strings.HasPrefix(msg, "{") && strings.Contains(msg, `"errorMessage"`) {
		var le struct {
			ErrorMessage string `json:"errorMessage"`
		}
		if json.Unmarshal([]byte(msg), &le) == nil && le.ErrorMessage != "" {
			return le.ErrorMessage, true
		}
	}
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"accessdenied",
		"nosuchbucket",
		"permanentredirect",
		"authorizationheadermalformed",
		"illegallocationconstraintexception",
		"sending report",
		"report_setup must be",
		"putobject",
		"task timed out",
		"panic:",
	} {
		if strings.Contains(lower, needle) {
			return msg, true
		}
	}
	return "", false
}

func diagnoseReportError(errMsg, bucket, region, accountID, logGroup string) string {
	lower := strings.ToLower(errMsg)
	switch {
	case strings.Contains(lower, "accessdenied"):
		return fmt.Sprintf("account %s may not be allowed by the central bucket policy (check your AWS Org or ask the central admin to allow %s via bedrock-fleet init --accounts), or run bedrock-admin apply if the Lambda role policy changed", accountID, accountID)
	case strings.Contains(lower, "nosuchbucket"):
		return fmt.Sprintf("bucket s3://%s was not found; check report.bucket in bedrock.yaml and run bedrock-admin apply", bucket)
	case strings.Contains(lower, "permanentredirect") ||
		strings.Contains(lower, "authorizationheadermalformed") ||
		strings.Contains(lower, "illegallocationconstraintexception") ||
		strings.Contains(lower, "wrong region") ||
		strings.Contains(lower, "endpoint"):
		return fmt.Sprintf("report.region (%s) does not match the region of s3://%s; fix report.region in bedrock.yaml and run bedrock-admin apply", region, bucket)
	case strings.Contains(lower, "report_setup"):
		return "the deployed Lambda's REPORT_SETUP setting is invalid; run bedrock-admin apply"
	default:
		return fmt.Sprintf("inspect %s in CloudWatch Logs and run bedrock-admin apply if settings changed", logGroup)
	}
}

func truncateLogLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}
