package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	ltypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schtypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/iamrole"
	"github.com/SUSE/bedrock-toolkit/internal/lambdacode"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// Environment variables of the monthly Lambda.
const (
	EnvSnapshotBucket = "SNAPSHOT_BUCKET"
	EnvSnapshotPrefix = "SNAPSHOT_PREFIX"
	// EnvSnapshotRegion is the region of SNAPSHOT_BUCKET when it isn't the Lambda's, for a setup
	// that reads a shared cost export in another region.
	EnvSnapshotRegion = "SNAPSHOT_REGION"
	EnvDenyPolicyArn  = "DENY_POLICY_ARN"
	EnvID             = "BEDROCK_ID"
	// EnvExportPrefix is the cost export's <prefix>/<name> in SNAPSHOT_BUCKET, read by the daily run.
	EnvExportPrefix = "EXPORT_PREFIX"
	// EnvReportSetup is the JSON fleet.Setup; set only when central reporting is on.
	EnvReportSetup = "REPORT_SETUP"
	// EnvVersion is the bedrock-admin version that last applied the setup. A version that doesn't
	// know it drops it, since apply replaces the whole environment, so readers of a shared cost
	// export can tell an owner last applied by an old version.
	EnvVersion = "BEDROCK_ADMIN_VERSION"
	// EnvDataRetention is the JSON data_retention setting, set only when the file sets one, so
	// export can write it back.
	EnvDataRetention = "DATA_RETENTION"
)

const scheduleIDPrefix = "bedrock-admin:id="

// LambdaMemoryMB is enough to read a month of the hourly cost export.
const LambdaMemoryMB = 1024

// LambdaRoleSpec and SchedulerRoleSpec are the Step 1.4 roles.
func LambdaRoleSpec(region, account, id, bucket, snapshotPrefix, exportPrefix, reportBucket string) iamrole.Spec {
	return iamrole.Spec{Name: policy.LambdaRole(id), Path: policy.Path,
		Description: "Runs the monthly Bedrock unpause Lambda",
		Trust:       policy.ServiceTrust("lambda.amazonaws.com", account), InlineName: policy.LambdaPolicy,
		Inline: policy.LambdaPermissions(region, account, id, bucket, snapshotPrefix, exportPrefix, reportBucket)}
}

func SchedulerRoleSpec(region, account, id string) iamrole.Spec {
	return iamrole.Spec{Name: policy.SchedulerRole(id), Path: policy.Path,
		Description: "Lets EventBridge Scheduler invoke the monthly Bedrock unpause Lambda",
		Trust:       policy.ServiceTrust("scheduler.amazonaws.com", account), InlineName: policy.SchedulerPolicy,
		Inline: policy.SchedulerPermissions(region, account, id)}
}

func (e *Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Env) lambdaEnv() map[string]string { return e.lambdaEnvWith(nil, nil) }

func (e *Env) lambdaEnvWith(adminRoles []string, appliedBy []fleet.Applier) map[string]string {
	env := map[string]string{
		EnvSnapshotBucket: e.Cfg.CostExport.Bucket,
		EnvSnapshotPrefix: e.Cfg.CostExport.SnapshotPrefix,
		EnvDenyPolicyArn:  policy.DenyPolicyArn(e.C.Account, e.Cfg.ID),
		EnvID:             e.Cfg.ID,
		EnvExportPrefix:   e.Cfg.ExportPrefix(),
	}
	if e.Version != "" {
		env[EnvVersion] = e.Version
	}
	if e.bucketRegion != "" && e.bucketRegion != e.Cfg.Region {
		env[EnvSnapshotRegion] = e.bucketRegion
	}
	if e.Cfg.Report.Enabled() {
		s := fleet.SetupFrom(e.Cfg, e.Version)
		// BaselineModels are compiled into the monthly-unpause binary too; omit from REPORT_SETUP
		// so Lambda environment variables stay well under AWS's 4 KB ceiling.
		s.BaselineModels = nil
		s.AdminRoles = adminRoles
		if s.IncludeEmails {
			s.AppliedBy = appliedBy
		}
		b, _ := json.Marshal(s)
		env[EnvReportSetup] = string(b)
	}
	if d := e.Cfg.DataRetention; d.Mode != "" || len(d.Regions) > 0 {
		b, _ := json.Marshal(d)
		env[EnvDataRetention] = string(b)
	}
	return env
}

// parseRetention reads EnvDataRetention; "" or bad JSON is the default.
func parseRetention(v string) config.DataRetention {
	var d config.DataRetention
	if v != "" {
		_ = json.Unmarshal([]byte(v), &d)
	}
	return d
}

// envChange describes how the Lambda's environment differs from want.
func envChange(have, want map[string]string) string {
	if have[EnvDataRetention] == want[EnvDataRetention] {
		return otherEnvChange(have, want)
	}
	rec := "record data_retention: " + parseRetention(want[EnvDataRetention]).Summary()
	h, w := maps.Clone(have), maps.Clone(want)
	delete(h, EnvDataRetention)
	delete(w, EnvDataRetention)
	if msg := otherEnvChange(h, w); msg != "" {
		return msg + "; " + rec
	}
	return rec
}

// otherEnvChange is envChange for everything but EnvDataRetention.
func otherEnvChange(have, want map[string]string) string {
	if maps.Equal(have, want) {
		return ""
	}
	for k := range mergeKeys(have, want) {
		if k != EnvReportSetup && k != EnvVersion && have[k] != want[k] {
			return "settings changed outside the file"
		}
	}
	if have[EnvReportSetup] == want[EnvReportSetup] {
		if v := want[EnvVersion]; v != "" {
			return "record bedrock-admin " + v
		}
		return "settings changed outside the file"
	}
	switch {
	case have[EnvReportSetup] == "":
		return "turn on the central report"
	case want[EnvReportSetup] == "":
		return "turn off the central report"
	}
	var hs, ws fleet.Setup
	hOK := json.Unmarshal([]byte(have[EnvReportSetup]), &hs) == nil
	wOK := json.Unmarshal([]byte(want[EnvReportSetup]), &ws) == nil
	if hOK && wOK && setupEqualIgnoringAppliedAt(hs, ws) && have[EnvVersion] == want[EnvVersion] {
		return ""
	}
	if wOK && ws.IncludeEmails && (!hOK || !hs.IncludeEmails) {
		return "update the central report settings: now with users' emails"
	}
	if hOK && wOK && hs.Display() != ws.Display() {
		return fmt.Sprintf("update the central report settings (display id %s → %s)", hs.Display(), ws.Display())
	}
	return "update the central report settings"
}

// setupEqualIgnoringAppliedAt compares two REPORT_SETUP payloads ignoring only applied_by
// timestamps so a repeat no-op apply or --dry-run by the same caller stays idempotent.
func setupEqualIgnoringAppliedAt(a, b fleet.Setup) bool {
	clear := func(in []fleet.Applier) []fleet.Applier {
		if len(in) == 0 {
			return nil
		}
		out := make([]fleet.Applier, len(in))
		for i, ap := range in {
			ap.AppliedAt = time.Time{}
			out[i] = ap
		}
		return out
	}
	a.AppliedBy, b.AppliedBy = clear(a.AppliedBy), clear(b.AppliedBy)
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ab) == string(bb)
}

func mergeKeys(a, b map[string]string) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

func (e *Env) monthlyLambda(ctx context.Context) ([]*plan.Item, error) {
	region, account := e.Cfg.Region, e.C.Account
	// The Lambda and its roles carry cost_export.tags too, so an org cleanup job that spares the
	// bucket spares the daily run as well.
	ls := LambdaRoleSpec(region, account, e.Cfg.ID, e.Cfg.CostExport.Bucket, e.Cfg.CostExport.SnapshotPrefix, e.Cfg.ExportPrefix(), e.Cfg.Report.Bucket)
	ls.Tags = e.keptTags()
	lr, err := e.roleItem(ctx, "1.4", "Lambda role "+policy.LambdaRole(e.Cfg.ID), ls)
	if err != nil {
		return nil, err
	}
	ss := SchedulerRoleSpec(region, account, e.Cfg.ID)
	ss.Tags = e.keptTags()
	sr, err := e.roleItem(ctx, "1.4", "scheduler role "+policy.SchedulerRole(e.Cfg.ID), ss)
	if err != nil {
		return nil, err
	}
	fn, err := e.function(ctx)
	if err != nil {
		return nil, err
	}
	perm, err := e.lambdaSNSPermission(ctx)
	if err != nil {
		return nil, err
	}
	sub, err := e.snsSubscription(ctx)
	if err != nil {
		return nil, err
	}
	sch, err := e.schedule(ctx, e.monthlySchedule())
	if err != nil {
		return nil, err
	}
	daily, err := e.schedule(ctx, e.dailySchedule())
	if err != nil {
		return nil, err
	}
	old, err := e.schedule(ctx, e.oldReportSchedule())
	if err != nil {
		return nil, err
	}
	out := []*plan.Item{lr, sr, fn, perm, sub, sch, daily}
	if old != nil {
		out = append(out, old)
	}
	return out, nil
}

func (e *Env) function(ctx context.Context) (*plan.Item, error) {
	it := e.item("1.4", "Lambda "+policy.LambdaName(e.Cfg.ID))
	zip, zerr := lambdacode.Zip()
	got, err := e.C.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(policy.LambdaName(e.Cfg.ID))})
	if err != nil && !awsx.IsNotFound(err) {
		return nil, fmt.Errorf("reading Lambda %s: %w", policy.LambdaName(e.Cfg.ID), err)
	}
	if _, err := e.sharedBucketRegion(ctx); err != nil {
		return nil, err
	}
	var prevAdminRoles []string
	var prevAppliedBy []fleet.Applier
	if err == nil && got != nil && got.Configuration != nil && got.Configuration.Environment != nil {
		if raw := got.Configuration.Environment.Variables[EnvReportSetup]; raw != "" {
			var s fleet.Setup
			if json.Unmarshal([]byte(raw), &s) == nil {
				prevAdminRoles = s.AdminRoles
				prevAppliedBy = s.AppliedBy
			}
		}
	}
	var callerARN string
	if e.C != nil {
		callerARN = e.C.CallerArn
	}
	var appliedBy []fleet.Applier
	if e.Cfg.Report.Emails() {
		appliedBy = fleet.MergeAppliedBy(prevAppliedBy, callerARN, e.now(), e.Version)
	}
	env := e.lambdaEnvWith(fleet.MergeAdminRoles(prevAdminRoles, callerARN), appliedBy)
	if err != nil {
		if zerr != nil {
			it.Op, it.Status = plan.Conflict, zerr.Error()
			return it, nil
		}
		it.Op, it.Details = plan.Create, []string{"create (runs 06:00 UTC on the 1st)"}
		it.Apply = func(ctx context.Context) error {
			in := &lambda.CreateFunctionInput{FunctionName: aws.String(policy.LambdaName(e.Cfg.ID)),
				Role:    aws.String(fmt.Sprintf("arn:aws:iam::%s:role%s%s", e.C.Account, policy.Path, policy.LambdaRole(e.Cfg.ID))),
				Runtime: ltypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
				Architectures: []ltypes.Architecture{ltypes.ArchitectureArm64},
				Code:          &ltypes.FunctionCode{ZipFile: zip}, Timeout: aws.Int32(300), MemorySize: aws.Int32(LambdaMemoryMB),
				Description: aws.String(lambdaDescription),
				Environment: &ltypes.Environment{Variables: env}, Tags: e.keptTags()}
			// A new role can't be assumed by Lambda for a few seconds.
			err := iamrole.Retry(ctx, 90*time.Second, func(err error) bool {
				var ip *ltypes.InvalidParameterValueException
				return errors.As(err, &ip) && strings.Contains(err.Error(), "assume")
			}, func() error { _, err := e.C.Lambda.CreateFunction(ctx, in); return err })
			if err != nil {
				return fmt.Errorf("creating Lambda %s: %w", policy.LambdaName(e.Cfg.ID), err)
			}
			return lambda.NewFunctionActiveV2Waiter(e.C.Lambda).Wait(ctx,
				&lambda.GetFunctionInput{FunctionName: aws.String(policy.LambdaName(e.Cfg.ID))}, 2*time.Minute)
		}
		return it, nil
	}
	if !e.owned(it, got.Tags[policy.IDTag]) {
		return it, nil
	}
	if zerr != nil {
		it.Op, it.Status = plan.Conflict, zerr.Error()
		return it, nil
	}
	c := got.Configuration
	codeChanged := aws.ToString(c.CodeSha256) != lambdacode.Sha256(zip)
	var have map[string]string
	if c.Environment != nil {
		have = c.Environment.Variables
	}
	change := envChange(have, env)
	if aws.ToInt32(c.MemorySize) != LambdaMemoryMB {
		change = strings.TrimPrefix(change+fmt.Sprintf("; memory %d → %d MB", aws.ToInt32(c.MemorySize), LambdaMemoryMB), "; ")
	}
	envChanged := change != ""
	addTags, tagDetails := lambdaTags(got.Tags, e.Cfg.CostExport.Tags)
	tagsChanged := len(addTags) > 0
	if codeChanged {
		it.Details = append(it.Details, "update code (deployed code differs from this bedrock-admin's)")
	}
	if envChanged {
		it.Details = append(it.Details, change)
	}
	it.Details = append(it.Details, tagDetails...)
	if codeChanged || envChanged || tagsChanged {
		it.Op = plan.Update
		it.Apply = func(ctx context.Context) error {
			if tagsChanged {
				if _, err := e.C.Lambda.TagResource(ctx, &lambda.TagResourceInput{Resource: c.FunctionArn, Tags: addTags}); err != nil {
					return fmt.Errorf("tagging Lambda %s: %w", policy.LambdaName(e.Cfg.ID), err)
				}
			}
			w := lambda.NewFunctionUpdatedV2Waiter(e.C.Lambda)
			get := &lambda.GetFunctionInput{FunctionName: aws.String(policy.LambdaName(e.Cfg.ID))}
			if codeChanged {
				if _, err := e.C.Lambda.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{
					FunctionName: aws.String(policy.LambdaName(e.Cfg.ID)), ZipFile: zip,
					Architectures: []ltypes.Architecture{ltypes.ArchitectureArm64}}); err != nil {
					return fmt.Errorf("updating Lambda code: %w", err)
				}
				if err := w.Wait(ctx, get, 2*time.Minute); err != nil {
					return err
				}
			}
			if envChanged {
				if _, err := e.C.Lambda.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{
					FunctionName: aws.String(policy.LambdaName(e.Cfg.ID)), Environment: &ltypes.Environment{Variables: env},
					MemorySize: aws.Int32(LambdaMemoryMB), Description: aws.String(lambdaDescription)}); err != nil {
					return fmt.Errorf("updating Lambda settings: %w", err)
				}
				return w.Wait(ctx, get, 2*time.Minute)
			}
			return nil
		}
	}
	return it, nil
}

// lambdaTags are the tags of want that have lacks or has with another value, for TagResource, which
// only adds: tags not in want are never removed. details say why, for the plan.
func lambdaTags(have, want map[string]string) (map[string]string, []string) {
	merged, details := tagUpdate(have, want)
	if merged == nil {
		return nil, nil
	}
	add := map[string]string{}
	for k, v := range want {
		if have[k] != v {
			add[k] = v
		}
	}
	return add, details
}

// ScheduleID reads the bedrock-admin id from a schedule's description (schedules have no tags).
func ScheduleID(description string) string {
	for _, f := range strings.Fields(description) {
		if v, ok := strings.CutPrefix(strings.TrimPrefix(f, "("), scheduleIDPrefix); ok {
			return strings.TrimSuffix(v, ")")
		}
	}
	return ""
}

// scheduleSpec is one EventBridge Scheduler schedule of the Lambda.
type scheduleSpec struct {
	Name, Expression, Description, Input string
	// Want is false when the schedule must not exist; Gone says why.
	Want bool
	Gone string
	// When is the human form of Expression for the plan.
	When string
}

func (e *Env) monthlySchedule() scheduleSpec {
	return scheduleSpec{Name: policy.ScheduleName(e.Cfg.ID), Expression: policy.ScheduleExpression, Want: true,
		Description: fmt.Sprintf("Runs %s at 06:00 UTC on the 1st (%s%s)", policy.LambdaName(e.Cfg.ID), scheduleIDPrefix, e.Cfg.ID),
		When:        policy.ScheduleExpression + " UTC"}
}

const lambdaDescription = "Pauses Bedrock users on SNS budget notifications, unpauses/re-arms on the 1st and saves the monthly snapshot; daily, enforces limits and writes usage files and the central report (bedrock-admin)"

func (e *Env) dailySchedule() scheduleSpec {
	when := "daily 07:00 UTC, users' usage files"
	if e.Cfg.Report.Enabled() {
		when += " and central report to s3://" + e.Cfg.Report.Bucket
	}
	return scheduleSpec{Name: policy.DailyScheduleName(e.Cfg.ID), Expression: policy.DailyScheduleExpression,
		Input: policy.DailyInput, Want: true, When: when,
		Description: fmt.Sprintf("Runs %s daily at 07:00 UTC: usage files and central report (%s%s)", policy.LambdaName(e.Cfg.ID), scheduleIDPrefix, e.Cfg.ID)}
}

// oldReportSchedule is bedrock-admin 1.1's report-only schedule, which the daily schedule replaces.
func (e *Env) oldReportSchedule() scheduleSpec {
	return scheduleSpec{Name: policy.ReportScheduleName(e.Cfg.ID), Gone: "replaced by " + policy.DailyScheduleName(e.Cfg.ID)}
}

// schedule returns nil when the schedule is neither wanted nor present.
func (e *Env) schedule(ctx context.Context, s scheduleSpec) (*plan.Item, error) {
	it := e.item("1.4", "schedule "+s.Name)
	target := &schtypes.Target{Arn: aws.String(policy.LambdaArn(e.Cfg.Region, e.C.Account, e.Cfg.ID)),
		RoleArn: aws.String(fmt.Sprintf("arn:aws:iam::%s:role%s%s", e.C.Account, policy.Path, policy.SchedulerRole(e.Cfg.ID)))}
	if s.Input != "" {
		target.Input = aws.String(s.Input)
	}
	got, err := e.C.Scheduler.GetSchedule(ctx, &scheduler.GetScheduleInput{Name: aws.String(s.Name)})
	if err != nil && !awsx.IsNotFound(err) {
		return nil, fmt.Errorf("reading schedule %s: %w", s.Name, err)
	}
	if err != nil {
		if !s.Want {
			return nil, nil
		}
		it.Op, it.Details = plan.Create, []string{"create (" + s.When + ")"}
		it.Apply = func(ctx context.Context) error {
			in := &scheduler.CreateScheduleInput{Name: aws.String(s.Name),
				ScheduleExpression: aws.String(s.Expression), ScheduleExpressionTimezone: aws.String("UTC"),
				FlexibleTimeWindow: &schtypes.FlexibleTimeWindow{Mode: schtypes.FlexibleTimeWindowModeOff},
				Target:             target, Description: aws.String(s.Description), State: schtypes.ScheduleStateEnabled}
			err := iamrole.Retry(ctx, 60*time.Second, func(err error) bool { return awsx.ErrorCode(err) == "ValidationException" },
				func() error { _, err := e.C.Scheduler.CreateSchedule(ctx, in); return err })
			if err != nil {
				return fmt.Errorf("creating schedule %s: %w", s.Name, err)
			}
			return nil
		}
		return it, nil
	}
	if !e.owned(it, ScheduleID(aws.ToString(got.Description))) {
		return it, nil
	}
	if !s.Want {
		it.Op, it.Details = plan.Delete, []string{"remove (" + s.Gone + ")"}
		it.Apply = func(ctx context.Context) error {
			_, err := e.C.Scheduler.DeleteSchedule(ctx, &scheduler.DeleteScheduleInput{Name: aws.String(s.Name)})
			return err
		}
		return it, nil
	}
	var d []string
	if aws.ToString(got.ScheduleExpression) != s.Expression || aws.ToString(got.ScheduleExpressionTimezone) != "UTC" {
		d = append(d, fmt.Sprintf("schedule %s %s → %s UTC", aws.ToString(got.ScheduleExpression),
			aws.ToString(got.ScheduleExpressionTimezone), s.Expression))
	}
	if got.State != schtypes.ScheduleStateEnabled {
		d = append(d, "disabled → enabled")
	}
	if got.Target == nil || aws.ToString(got.Target.Arn) != aws.ToString(target.Arn) || aws.ToString(got.Target.RoleArn) != aws.ToString(target.RoleArn) ||
		aws.ToString(got.Target.Input) != aws.ToString(target.Input) {
		d = append(d, "target changed outside the file")
	}
	if len(d) > 0 {
		it.Op, it.Details = plan.Update, d
		it.Apply = func(ctx context.Context) error {
			_, err := e.C.Scheduler.UpdateSchedule(ctx, &scheduler.UpdateScheduleInput{Name: aws.String(s.Name),
				ScheduleExpression: aws.String(s.Expression), ScheduleExpressionTimezone: aws.String("UTC"),
				FlexibleTimeWindow: &schtypes.FlexibleTimeWindow{Mode: schtypes.FlexibleTimeWindowModeOff},
				Target:             target, Description: aws.String(s.Description), State: schtypes.ScheduleStateEnabled})
			return err
		}
	}
	return it, nil
}

// Deployed is where a setup's monthly Lambda reads the cost export and writes snapshots.
type Deployed struct{ Bucket, SnapshotPrefix, ExportPrefix string }

// DeployedExport reads the cost export settings of the id's Lambda; ok is false when it has none.
func DeployedExport(ctx context.Context, l interface {
	GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error)
}, id string) (d Deployed, ok bool, err error) {
	f, err := l.GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{FunctionName: aws.String(policy.LambdaName(id))})
	if awsx.IsNotFound(err) {
		return Deployed{}, false, nil
	}
	if err != nil {
		return Deployed{}, false, fmt.Errorf("reading Lambda %s: %w", policy.LambdaName(id), err)
	}
	if f.Environment == nil || f.Environment.Variables[EnvSnapshotBucket] == "" {
		return Deployed{}, false, nil
	}
	v := f.Environment.Variables
	return Deployed{Bucket: v[EnvSnapshotBucket], SnapshotPrefix: v[EnvSnapshotPrefix], ExportPrefix: v[EnvExportPrefix]}, true, nil
}

// DeployedReport is the report: setting of the id's deployed Lambda; zero when reporting is off or
// the Lambda is missing.
func DeployedReport(ctx context.Context, l interface {
	GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error)
}, id string) (config.Report, error) {
	f, err := l.GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{FunctionName: aws.String(policy.LambdaName(id))})
	if awsx.IsNotFound(err) {
		return config.Report{}, nil
	}
	if err != nil {
		return config.Report{}, fmt.Errorf("reading Lambda %s: %w", policy.LambdaName(id), err)
	}
	if f.Environment == nil || f.Environment.Variables[EnvReportSetup] == "" {
		return config.Report{}, nil
	}
	var s struct {
		Bucket        string `json:"bucket"`
		BucketRegion  string `json:"bucket_region"`
		IncludeEmails *bool  `json:"include_emails"`
	}
	if err := json.Unmarshal([]byte(f.Environment.Variables[EnvReportSetup]), &s); err != nil {
		return config.Report{}, fmt.Errorf("reading %s of Lambda %s: %w", EnvReportSetup, policy.LambdaName(id), err)
	}
	r := config.Report{Bucket: s.Bucket, Region: s.BucketRegion}
	// Absent: written before emails became the default, with include_emails unset or false; leave it
	// unset, as for any setup that upgrades. Only an explicit false opts out.
	if s.IncludeEmails != nil && !*s.IncludeEmails {
		r.IncludeEmails = aws.Bool(false)
	}
	return r, nil
}

// DeployedAdminRoles reads the admin_roles recorded in the id's deployed Lambda REPORT_SETUP env;
// nil when absent or when the Lambda is missing.
func DeployedAdminRoles(ctx context.Context, l interface {
	GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error)
}, id string) []string {
	s, ok := DeployedReportSetup(ctx, l, id)
	if !ok {
		return nil
	}
	return s.AdminRoles
}

// DeployedReportSetup reads the fleet.Setup recorded in the id's deployed Lambda REPORT_SETUP env.
func DeployedReportSetup(ctx context.Context, l interface {
	GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error)
}, id string) (fleet.Setup, bool) {
	f, err := l.GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{FunctionName: aws.String(policy.LambdaName(id))})
	if err != nil || f.Environment == nil || f.Environment.Variables[EnvReportSetup] == "" {
		return fleet.Setup{}, false
	}
	var s fleet.Setup
	if json.Unmarshal([]byte(f.Environment.Variables[EnvReportSetup]), &s) != nil {
		return fleet.Setup{}, false
	}
	return s, true
}

// DeployedDisplayID reads the display_id recorded in the id's deployed Lambda REPORT_SETUP env;
// empty when absent or when the Lambda is missing.
func DeployedDisplayID(ctx context.Context, l interface {
	GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error)
}, id string) string {
	f, err := l.GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{FunctionName: aws.String(policy.LambdaName(id))})
	if err != nil || f.Environment == nil || f.Environment.Variables[EnvReportSetup] == "" {
		return ""
	}
	var s fleet.Setup
	if json.Unmarshal([]byte(f.Environment.Variables[EnvReportSetup]), &s) != nil {
		return ""
	}
	return s.DisplayID
}

// DeployedWebSearchFlag reports whether the id's deployed Lambda REPORT_SETUP env has web_search: true.
func DeployedWebSearchFlag(ctx context.Context, l interface {
	GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error)
}, id string) bool {
	f, err := l.GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{FunctionName: aws.String(policy.LambdaName(id))})
	if err != nil || f.Environment == nil || f.Environment.Variables[EnvReportSetup] == "" {
		return false
	}
	var s struct {
		WebSearch bool `json:"web_search"`
	}
	if json.Unmarshal([]byte(f.Environment.Variables[EnvReportSetup]), &s) != nil {
		return false
	}
	return s.WebSearch
}

// DeployedDataRetention reads the data_retention setting recorded in the id's Lambda; the default
// when there is no Lambda or no setting.
func DeployedDataRetention(ctx context.Context, l interface {
	GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error)
}, id string) (config.DataRetention, error) {
	f, err := l.GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{FunctionName: aws.String(policy.LambdaName(id))})
	if awsx.IsNotFound(err) {
		return config.DataRetention{}, nil
	}
	if err != nil {
		return config.DataRetention{}, fmt.Errorf("reading Lambda %s: %w", policy.LambdaName(id), err)
	}
	if f.Environment == nil {
		return config.DataRetention{}, nil
	}
	return parseRetention(f.Environment.Variables[EnvDataRetention]), nil
}
