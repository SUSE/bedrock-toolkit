// Command monthly-unpause is the Lambda that handles:
//   - SNS budget notifications (Records[].EventSource == "aws:sns"): re-verifies live spend and
//     limit via budgets:DescribeBudget and pauses the user idempotently.
//   - Monthly schedule ({}): saves a snapshot of the limit and pause state of its id's users for
//     the month that ended, then re-arms every user that is budget-paused or off, keeping pauses by
//     hand in place.
//   - Daily schedule ({"action":"daily"}): enforces limits for any armed user over threshold
//     (safety net), writes each user's usage file from the cost export, and with central reporting
//     on sends the setup's report and daily usage to the central bucket.
//
// bedrock-admin apply deploys one per id.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/budgets"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	bedrockconfig "github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/pause"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// event is either an EventBridge Scheduler payload ({"action": ""|"daily"|"report"}) or an SNS
// event ({"Records": [{"EventSource": "aws:sns", "Sns": {...}}]}).
type event struct {
	Action  string      `json:"action"`
	Records []snsRecord `json:"Records"`
}

type snsRecord struct {
	EventSource string `json:"EventSource"`
	Sns         struct {
		TopicArn string `json:"TopicArn"`
		Subject  string `json:"Subject"`
		Message  string `json:"Message"`
	} `json:"Sns"`
}

func handler(ctx context.Context, ev event) (any, error) {
	if len(ev.Records) > 0 {
		return handleSNS(ctx, ev.Records)
	}
	switch ev.Action {
	case "":
		return monthly(ctx)
	case "daily", "report":
		return nil, daily(ctx)
	}
	return nil, fmt.Errorf("unknown action %q", ev.Action)
}

func handleSNS(ctx context.Context, records []snsRecord) ([]pause.CheckResult, error) {
	setupID := os.Getenv("BEDROCK_ID")
	if setupID == "" {
		return nil, fmt.Errorf("BEDROCK_ID must be set")
	}
	m, _, err := manager(ctx, setupID)
	if err != nil {
		return nil, err
	}
	return processSNSRecords(ctx, m, setupID, records)
}

func processSNSRecords(ctx context.Context, m *pause.Manager, setupID string, records []snsRecord) ([]pause.CheckResult, error) {
	var results []pause.CheckResult
	var errs []error
	for _, rec := range records {
		if rec.EventSource != "aws:sns" {
			continue
		}
		if rec.Sns.TopicArn != "" && !pause.IsPauseTopicArn(rec.Sns.TopicArn, m.Account, setupID) {
			log.Printf("ignoring SNS message from foreign topic %s", rec.Sns.TopicArn)
			continue
		}
		budgetName := pause.ParseBudgetName(rec.Sns.Subject, rec.Sns.Message, setupID)
		if budgetName == "" {
			log.Printf("ignoring SNS message without a %s budget name (subject=%q)", setupID, rec.Sns.Subject)
			continue
		}
		res, err := m.CheckAndPause(ctx, budgetName)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", budgetName, err))
			continue
		}
		log.Printf("sns %s: %s (spend=$%.2f trigger=$%.2f)", res.Budget, res.Action, res.SpendUSD, res.TriggerUSD)
		results = append(results, res)
	}
	return results, errors.Join(errs...)
}

// manager builds the pause manager of the Lambda's id; budgets lives in us-east-1.
func manager(ctx context.Context, setupID string) (*pause.Manager, aws.Config, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRetryMaxAttempts(10)) // as awsx.RetryMaxAttempts: Budgets throttles
	if err != nil {
		return nil, cfg, err
	}
	id, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return nil, cfg, err
	}
	budgetsCfg := cfg.Copy()
	budgetsCfg.Region = "us-east-1"
	return &pause.Manager{Budgets: budgets.NewFromConfig(budgetsCfg), IAM: iam.NewFromConfig(cfg), Account: aws.ToString(id.Account), ID: setupID}, cfg, nil
}

func putJSON(ctx context.Context, c *s3.Client, bucket, key string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
		Body: bytes.NewReader(b), ContentType: aws.String("application/json")})
	return err
}

// daily writes the users' usage files and, with central reporting on, the report.
func daily(ctx context.Context) error {
	bucket, prefix, setupID := os.Getenv("SNAPSHOT_BUCKET"), os.Getenv("EXPORT_PREFIX"), os.Getenv("BEDROCK_ID")
	if bucket == "" || prefix == "" || setupID == "" {
		return fmt.Errorf("SNAPSHOT_BUCKET, EXPORT_PREFIX and BEDROCK_ID must be set")
	}
	var setup *fleet.Setup
	if v := os.Getenv("REPORT_SETUP"); v != "" {
		setup = &fleet.Setup{}
		if err := json.Unmarshal([]byte(v), setup); err != nil || setup.Bucket == "" || setup.BucketRegion == "" {
			return fmt.Errorf("REPORT_SETUP must be the report setup: %w", err)
		}
	}
	m, cfg, err := manager(ctx, setupID)
	if err != nil {
		return err
	}
	snap, discovered, err := m.TakeSnapshot(ctx, "")
	if err != nil {
		return err
	}
	// Daily safety-net: pause any armed user whose live budget spend has reached their trigger.
	enforced, enforceErr := m.EnforceDiscovered(ctx, discovered)
	for _, b := range enforced.Paused {
		log.Printf("daily safety-net paused %s", b)
	}
	if enforceErr != nil {
		log.Printf("daily safety-net errors: %v", enforceErr)
	}
	var us []usage.User
	for _, u := range snap.Users {
		us = append(us, usage.User{Email: u.Email, Role: u.Role, Product: u.Product})
	}
	s3c := snapshotClient(cfg, os.Getenv("SNAPSHOT_REGION"))
	run := usage.DailyRun{Account: m.Account, ID: setupID, Users: us, Now: time.Now(),
		Source:   &usage.S3Source{S3: s3c, Bucket: bucket, Prefix: prefix},
		PutUsage: func(ctx context.Context, key string, v any) error { return putJSON(ctx, s3c, bucket, key, v) }}
	var central *s3.Client
	var regions map[string][]string
	if setup != nil {
		central = centralClient(cfg, setup.BucketRegion)
		run.FleetPeople = setup.IncludeEmails
		month := run.Now.UTC().Format("2006-01")
		run.Lines = func(m string, lines []usage.Line) {
			if m == month {
				regions = usage.UserRegions(setupID, lines, us)
			}
		}
		run.PutFleet = func(ctx context.Context, month string, v usage.FleetUsage) error {
			return putJSON(ctx, central, setup.Bucket, fleet.UsageKey(m.Account, setupID, month), v)
		}
	}
	err = errors.Join(enforceErr, run.Run(ctx, func(f string, a ...any) { log.Printf(f, a...) }))
	// Next to the rows read, so a trend towards the limit shows before a run runs out of memory.
	log.Printf("peak memory %d MB of %s MB", usage.PeakRSS()>>20, os.Getenv("AWS_LAMBDA_FUNCTION_MEMORY_SIZE"))
	if setup != nil {
		err = errors.Join(err, report(ctx, m, cfg, central, s3c, bucket, os.Getenv("SNAPSHOT_PREFIX"), *setup, regions))
	}
	return err
}

// snapshotClient is the S3 client for SNAPSHOT_BUCKET: in region (SNAPSHOT_REGION) when the setup
// reads a shared cost export in another region, else in the Lambda's.
func snapshotClient(cfg aws.Config, region string) *s3.Client {
	if region == "" {
		region = cfg.Region
	}
	return centralClient(cfg, region)
}

func centralClient(cfg aws.Config, region string) *s3.Client {
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.Region = region
		o.DisableLogOutputChecksumValidationSkipped = true
	})
}

// report sends the setup's report; regions is each user's regions called from this month (by
// lower-case email), from the cost export.
func report(ctx context.Context, m *pause.Manager, cfg aws.Config, centralS3, snapS3 *s3.Client, snapBucket, snapPrefix string, s fleet.Setup, regions map[string][]string) error {
	us, err := fleet.Collect(ctx, m, iam.NewFromConfig(cfg))
	if err != nil {
		return err
	}
	fleet.SetRegions(us, regions)
	if len(s.BaselineModels) == 0 {
		s.BaselineModels = bedrockconfig.BaselineAllGeos()
	}
	r := fleet.Build(s, m.Account, fleet.StatusActive, fleet.SourceLambda, us, time.Now())
	if snap, err := fleet.ReadConfigSnapshot(ctx, snapS3, snapBucket, snapPrefix); err != nil {
		log.Printf("warning: reading config snapshot: %v", err)
	} else {
		r.Config = snap
	}
	if err := fleet.Send(ctx, centralS3, s.Bucket, r); err != nil {
		return err
	}
	log.Printf("sent s3://%s/%s (%s)", s.Bucket, fleet.Key(r.Account, r.ID), r.Users.Text())
	return nil
}

func monthly(ctx context.Context) (pause.MonthlyResult, error) {
	bucket, prefix, setupID := os.Getenv("SNAPSHOT_BUCKET"), os.Getenv("SNAPSHOT_PREFIX"), os.Getenv("BEDROCK_ID")
	if bucket == "" || prefix == "" || setupID == "" {
		return pause.MonthlyResult{}, fmt.Errorf("SNAPSHOT_BUCKET, SNAPSHOT_PREFIX and BEDROCK_ID must be set")
	}
	m, cfg, err := manager(ctx, setupID)
	if err != nil {
		return pause.MonthlyResult{}, err
	}
	s3c := snapshotClient(cfg, os.Getenv("SNAPSHOT_REGION"))
	save := func(ctx context.Context, s pause.Snapshot) error {
		b, err := json.MarshalIndent(s, "", "  ")
		if err != nil {
			return err
		}
		key := pause.SnapshotKey(prefix, s.Month)
		_, err = s3c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
			Body: bytes.NewReader(b), ContentType: aws.String("application/json")})
		if err == nil {
			log.Printf("saved s3://%s/%s (%d users)", bucket, key, len(s.Users))
		}
		return err
	}
	res, err := m.Monthly(ctx, save)
	for b, d := range res.Done {
		log.Printf("%s: %s", b, d)
	}
	return res, err
}

func main() { lambda.Start(handler) }
