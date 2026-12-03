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
	r := fleet.Build(fleet.SetupFrom(cfg, a.Version), c.Account, status, source, us, a.Now())
	r.MovedTo = movedTo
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
