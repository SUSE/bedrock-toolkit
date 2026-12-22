package admincli

import (
	"context"
	"errors"
	"fmt"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
)

// sendReport writes the setup's report to the central bucket when report: is set. movedTo is the
// new id with fleet.StatusMoved. A failure is a warning: the report must never fail the command
// that triggered it.
func (a *App) sendReport(ctx context.Context, cfg *config.Config, c *awsx.Clients, status, source, movedTo string) {
	if !cfg.Report.Enabled() {
		return
	}
	var us []fleet.User
	if status == fleet.StatusActive {
		var err error
		us, err = fleet.Collect(ctx, a.usersEnv(ctx, cfg, c).Pause, c.IAM)
		if err != nil {
			_, _ = fmt.Fprintf(a.Err, "warning: central report not sent: %v\n", err)
			return
		}
	}
	setup := fleet.SetupFrom(cfg, a.Version)
	var prevAdminRoles []string
	var prevAppliedBy []fleet.Applier
	if c.Lambda != nil {
		if prev, ok := account.DeployedReportSetup(ctx, c.Lambda, cfg.ID); ok {
			prevAdminRoles = prev.AdminRoles
			prevAppliedBy = prev.AppliedBy
		}
	}
	if len(prevAdminRoles) == 0 || (setup.IncludeEmails && len(prevAppliedBy) == 0) {
		if old, ok, err := fleet.ReadOne(ctx, c.S3In(cfg.Report.Region), cfg.Report.Bucket, c.Account, cfg.ID); err == nil && ok {
			if len(prevAdminRoles) == 0 {
				prevAdminRoles = old.AdminRoles
			}
			if setup.IncludeEmails && len(prevAppliedBy) == 0 {
				prevAppliedBy = old.AppliedBy
			}
		}
	}
	setup.AdminRoles = fleet.MergeAdminRoles(prevAdminRoles, c.CallerArn)
	if setup.IncludeEmails {
		setup.AppliedBy = fleet.MergeAppliedBy(prevAppliedBy, c.CallerArn, a.Now(), a.Version)
	}
	r := fleet.Build(setup, c.Account, status, source, us, a.Now())
	r.MovedTo = movedTo
	if status == fleet.StatusActive {
		if snap, err := fleet.BuildConfigSnapshot(cfg, a.Now()); err != nil {
			_, _ = fmt.Fprintf(a.Err, "warning: config snapshot not built: %v\n", err)
		} else if snap != nil {
			r.Config = snap
			if cfg.CostExport.Bucket != "" && c.S3 != nil {
				s3c := c.S3In(cfg.Region)
				if cfg.CostExport.SharedWith != "" {
					if region, exists, err := c.BucketRegion(ctx, cfg.CostExport.Bucket); err == nil && exists {
						s3c = c.S3In(region)
					}
				}
				if err := fleet.SendConfigSnapshot(ctx, s3c, cfg.CostExport.Bucket, cfg.CostExport.SnapshotPrefix, snap); err != nil {
					_, _ = fmt.Fprintf(a.Err, "warning: config snapshot not saved for daily report: %v\n", shortAWSError(err.Error()))
				}
			}
		}
	}
	if status == fleet.StatusActive && cfg.CostExport.Bucket != "" {
		owns := cfg.CostExport.SharedWith == ""
		if !owns {
			if id, _, ok, err := account.BucketID(ctx, c, cfg.CostExport.Bucket); err == nil && ok && id == cfg.ID {
				owns = true
				r.SharedWith = ""
			}
		}
		if owns {
			if readers, err := account.BucketUsers(ctx, c, cfg.CostExport.Bucket, cfg.ID); err == nil {
				r.ExportReaders = readers
			}
		}
	}
	if err := fleet.Send(ctx, c.S3In(cfg.Report.Region), cfg.Report.Bucket, r); err != nil {
		_, _ = fmt.Fprintf(a.Err, "warning: central report not sent: %v\n", shortAWSError(err.Error()))
		return
	}
	a.Info("%s\n", reportSent(cfg.Report, fleet.Key(c.Account, cfg.ID)))
}

// reportSent is the line after a report is sent: where to, and whether it has the users' emails,
// which leave the account, with how to opt out.
func reportSent(r config.Report, key string) string {
	what := "counts only, as include_emails is false"
	if r.Emails() {
		what = "with each user's email; set include_emails: false under report: to send counts only"
	}
	return fmt.Sprintf("Sent the central report to s3://%s/%s (%s).", r.Bucket, key, what)
}

// applied reports whether apply changed or checked everything without a failure (pending items such
// as conflicts still count).
func applied(err error) bool {
	var ee *cli.ExitError
	return err == nil || (errors.As(err, &ee) && ee.Code == cli.Problem)
}
