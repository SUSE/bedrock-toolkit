package admincli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
)

func (a *App) uninstallCmd() *cobra.Command {
	var deleteData bool
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the account setup (refuses while users remain)",
		Long: `uninstall removes the account setup this config's id created: the monthly Lambda and its schedule,
the pause SNS topic, the bedrock-deny policy, the web search gateway and the cost export. It refuses while personal roles
remain (remove the users from the file and apply first). The cost export bucket, with the billing history
and snapshots, is kept unless --delete-data is given. It asks first unless --yes is given.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cfg, err := a.Load()
			if err != nil {
				return err
			}
			c, err := a.clients(ctx, cfg)
			if err != nil {
				return err
			}
			env := a.accountEnv(cfg, c, a.Err)
			items, err := env.Uninstall(ctx, deleteData)
			if err != nil {
				return err
			}
			p := &plan.Plan{Header: fmt.Sprintf("Uninstall %s (id %s) from account %s", cfg.Path, cfg.Display(), c.Account), Items: items}
			if p.Changes() == 0 {
				if a.JSON {
					return plan.RenderJSON(a.Out, p)
				}
				plan.Render(a.Out, p, a.Quiet)
				return nil
			}
			roles, err := account.UserRoles(ctx, c.IAM, cfg.ID)
			if err != nil {
				return err
			}
			if len(roles) > 0 {
				return fmt.Errorf("%d personal roles remain (%s); offboard them first (users: [] then bedrock-admin apply --yes)",
					len(roles), strings.Join(roles, ", "))
			}
			if a.JSON {
				if err := plan.RenderJSON(a.Out, p); err != nil {
					return err
				}
			} else {
				plan.Render(a.Out, p, a.Quiet)
			}
			if a.DryRun {
				return nil
			}
			if err := a.confirmRemoval("uninstall", items); err != nil {
				return err
			}
			for _, it := range items {
				if it.Apply == nil {
					continue
				}
				a.Info("- Step %s %s\n", it.Step, it.Target)
				if err := it.Apply(ctx); err != nil {
					return fmt.Errorf("removing %s: %w", it.Target, err)
				}
			}
			a.Info("Uninstalled.\n")
			a.sendReport(ctx, cfg, c, fleet.StatusUninstalled, fleet.SourceUninstall, "")
			return nil
		},
	}
	cmd.Flags().BoolVar(&deleteData, "delete-data", false, "also delete the cost export bucket (billing history and snapshots); S3 may not let you reuse its name right away")
	return cmd
}

// confirmRemoval asks before removing items unless --yes is given, and asks again before deleting
// the cost export bucket; a no keeps it. cmd names the command in the error without a terminal.
func (a *App) confirmRemoval(cmd string, items []*plan.Item) error {
	if a.Yes {
		return nil
	}
	if !cli.IsTerminal(a.In) {
		return fmt.Errorf("%s needs --yes when not run from a terminal", cmd)
	}
	pr := cli.NewPrompter(a.In, a.Err)
	ok, err := pr.Confirm("Remove these?")
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("cancelled")
	}
	for _, it := range items {
		if it.Apply == nil || it.Op != plan.Delete || !account.IsBucket(it) {
			continue
		}
		_, _ = fmt.Fprintf(a.Err, "\nThe %s %s.\n", it.Target, account.BucketDeleteNote)
		ok, err := pr.Confirm("Delete the bucket too?")
		if err != nil {
			return err
		}
		if !ok {
			it.Apply = nil
			a.Info("Keeping %s.\n", it.Target)
		}
	}
	return nil
}

// Check is one doctor result.
type Check = cli.Check

func printChecks(a *App, checks []Check) error {
	return cli.PrintChecks(a.Out, checks, a.JSON, a.Quiet)
}

func (a *App) doctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check the admin's environment: credentials, permissions, account setup, cost export data, central report, models",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return printChecks(a, a.doctor(cmd.Context()))
		},
	}
}

func (a *App) doctor(ctx context.Context) []Check {
	var out []Check
	cfg, err := a.Load()
	if err != nil {
		return append(out, Check{Name: "config", Detail: err.Error(), Fix: "fix the file, or create one with bedrock-admin configure"})
	}
	out = append(out, Check{Name: "config", OK: true, Detail: fmt.Sprintf("%s (id %s, %d users)", cfg.Path, cfg.Display(), len(cfg.Users))})
	c, err := a.clients(ctx, cfg)
	if err != nil {
		fix := "bedrock-admin login"
		if p := a.ProfileFor(cfg); p != "" {
			fix += " --profile " + p
		}
		return append(out, Check{Name: "credentials", Detail: err.Error(), Fix: fix})
	}
	out = append(out, Check{Name: "credentials", OK: true, Detail: fmt.Sprintf("%s (account %s)", c.CallerArn, c.Account)})
	env := a.accountEnv(cfg, c, nil)
	items, err := env.Plan(ctx)
	if err != nil {
		fix := ""
		if awsx.IsAccessDenied(err) {
			fix = "use an admin role with IAM, Budgets, SNS, Data Exports, S3, Lambda, EventBridge Scheduler, Cost Explorer, Bedrock and Bedrock AgentCore rights"
		}
		out = append(out, Check{Name: "permissions", Detail: err.Error(), Fix: fix})
	} else {
		out = append(out, Check{Name: "permissions", OK: true, Detail: "read every part of the account setup"})
		out = append(out, planItemChecks(items)...)
	}
	bCheck, ssoSets := blockCheck(ctx, c)
	out = append(out, bCheck)
	out = append(out, a.exportData(ctx, cfg, c))
	if cfg.Report.Enabled() {
		out = append(out, centralReportChecks(ctx, cfg, c.Account, awsReportInspector{c}, a.Time())...)
	} else {
		out = append(out, centralReportOffCheck(cfg))
	}
	// Every model of the setup: models: and the baseline, each from a region that offers it.
	availabilityOK := err == nil && step15AvailabilityPassed(items)
	mChecks, policyDenied := modelChecks(ctx, cfg.EnableModels(), cfg.Region, c.CallerArn, c.Account, ssoSets, availabilityOK,
		func(ctx context.Context, region, model string) error {
			rc := c.Runtime
			if region != cfg.Region {
				rc = c.RuntimeIn(region)
			}
			return account.TestCall(ctx, rc, model)
		})
	if policyDenied {
		rewriteFirstCallFixes(out, items)
	}
	out = append(out, mChecks...)
	return out
}

const firstCallPolicyDeniedFix = `model calls are denied by policy; see the "models" check below`

func planItemChecks(items []*plan.Item) []Check {
	out := make([]Check, 0, len(items))
	for _, it := range items {
		ch := Check{Name: "Step " + it.Step + " " + it.Target, OK: !it.Op.Pending(), Detail: it.Status}
		if len(it.Details) > 0 {
			ch.Detail = strings.Join(it.Details, ", ")
		}
		switch it.Op {
		case plan.Conflict:
			ch.Fix = "see the detail; bedrock-admin never takes over resources it didn't create"
		case plan.Create, plan.Update, plan.Delete:
			ch.Fix = "bedrock-admin apply"
		}
		if len(it.Warnings) > 0 {
			ch.Warn, ch.Fix = true, strings.Join(it.Warnings, "; ")
		}
		out = append(out, ch)
	}
	return out
}

func rewriteFirstCallFixes(checks []Check, items []*plan.Item) {
	firstCallNames := make(map[string]bool)
	for _, it := range items {
		if account.IsModelFirstCallPending(it) {
			firstCallNames["Step "+it.Step+" "+it.Target] = true
		}
	}
	if len(firstCallNames) == 0 {
		return
	}
	for i := range checks {
		if firstCallNames[checks[i].Name] && !checks[i].OK && !checks[i].Warn {
			checks[i].Fix = firstCallPolicyDeniedFix
		}
	}
}

func step15AvailabilityPassed(items []*plan.Item) bool {
	seen := 0
	for _, it := range items {
		if it.Step == "1.5" && strings.HasPrefix(it.Target, "model ") {
			seen++
			if it.Op != plan.OK && it.Op != plan.Update && !account.IsModelFirstCallPending(it) {
				return false
			}
		}
	}
	return seen > 0
}

func policyDeniedFix(callerArn, accountID string, ssoSets []string) string {
	caller := callerArn
	if caller == "" {
		caller = "this caller"
	}
	acct := accountID
	if acct == "" {
		acct = "<account>"
	}
	callerPS := account.CallerPermissionSet(callerArn)
	var otherPresent, otherDefaults []string
	for _, ps := range config.DefaultAdminPermissionSets() {
		if ps == callerPS {
			continue
		}
		otherDefaults = append(otherDefaults, ps)
		if slices.Contains(ssoSets, ps) {
			otherPresent = append(otherPresent, ps)
		}
	}
	var action string
	switch {
	case callerPS != "" && len(otherPresent) > 0:
		action = fmt.Sprintf("You are signed in with permission set %s; sign in with %s (which exists in this account), "+
			"or ask your Organizations admin to update the block's exemption to include %s.",
			callerPS, strings.Join(otherPresent, " or "), callerPS)
	case callerPS != "":
		action = fmt.Sprintf("You are signed in with permission set %s; ask your Organizations admin to assign %s to this account "+
			"or update the block's exemption to include %s.",
			callerPS, strings.Join(otherDefaults, " or "), callerPS)
	case len(otherPresent) > 0:
		action = fmt.Sprintf("Sign in with %s (which exists in this account), "+
			"or ask your Organizations admin to check the block's exemption.",
			strings.Join(otherPresent, " or "))
	default:
		action = fmt.Sprintf("Ask your Organizations admin to assign %s to this account or check the block's exemption.",
			strings.Join(otherDefaults, " or "))
	}
	return fmt.Sprintf("calls from %s are denied by policy, not model access; likely an Organizations SCP — "+
		"bedrock-personal-role-only-%s (from bedrock-admin block apply --method scp, or a hand-written copy) exempting a different --admin-permission-set, "+
		"or an AWS Budgets AI cost block SCP tagged budgets:managed. %s "+
		"bedrock-admin can't read SCPs from a member account. "+
		"Have a user verify with `bedrock doctor`, and ask your Organizations admin to check with "+
		"`aws organizations list-policies-for-target --target-id %s --filter SERVICE_CONTROL_POLICY` (account and parent OUs/root) "+
		"and `aws organizations describe-policy --policy-id <id>`. "+
		"See admin-guide.md#troubleshooting-model-calls-denied-by-policy", caller, acct, action, acct)
}

func modelChecks(ctx context.Context, models []string, cfgRegion, callerArn, accountID string, ssoSets []string, availabilityOK bool,
	testCall func(ctx context.Context, region, model string) error) ([]Check, bool) {
	checks := make([]Check, 0, len(models))
	empty403Count := 0
	for _, m := range models {
		ch := Check{Name: "model " + m}
		r := config.ModelRegion(cfgRegion, m)
		if r != cfgRegion {
			ch.Name += " (in " + r + ")"
		}
		if err := testCall(ctx, r, m); err != nil {
			if awsx.IsEmptyAccessDenied(err) {
				empty403Count++
			}
			ch.Detail, ch.Fix = err.Error(), "enable the model in the Bedrock console (Model access) or check models: in the file"
		} else {
			ch.OK, ch.Detail = true, "test call ok"
		}
		checks = append(checks, ch)
	}
	if len(models) > 0 && availabilityOK && empty403Count == len(models) {
		caller := callerArn
		if caller == "" {
			caller = "this caller"
		}
		return []Check{{
			Name:   fmt.Sprintf("models (%d)", len(models)),
			OK:     false,
			Detail: fmt.Sprintf("all %d test calls from %s were denied by policy (403 AccessDenied with no message), while Step 1.5 availability passed", len(models), caller),
			Fix:    policyDeniedFix(callerArn, accountID, ssoSets),
		}}, true
	}
	return checks, false
}

// exportData checks that the cost export has delivered files lately.
func (a *App) exportData(ctx context.Context, cfg *config.Config, c *awsx.Clients) Check {
	ch := Check{Name: "cost export data"}
	prefix := cfg.ExportPrefix() + "/data/"
	var newest time.Time
	var keys []string
	p := s3.NewListObjectsV2Paginator(c.BucketS3(ctx, cfg.CostExport.Bucket), &s3.ListObjectsV2Input{Bucket: aws.String(cfg.CostExport.Bucket), Prefix: aws.String(prefix)})
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if err != nil {
			ch.Detail, ch.Fix = err.Error(), "bedrock-admin apply (Step 1.1)"
			return ch
		}
		for _, o := range r.Contents {
			if o.LastModified != nil && o.LastModified.After(newest) {
				newest = *o.LastModified
			}
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	if len(keys) == 0 {
		ch.Detail = fmt.Sprintf("no files under s3://%s/%s yet", cfg.CostExport.Bucket, prefix)
		ch.Fix = "the first delivery comes up to 24 h after the export is created; check again later"
		return ch
	}
	sort.Strings(keys)
	age := a.Time().Sub(newest)
	ch.Detail = fmt.Sprintf("%d files, newest %s (%s ago)", len(keys), newest.UTC().Format("2006-01-02 15:04 UTC"), age.Round(time.Hour))
	if age > 48*time.Hour {
		ch.Fix = "AWS refreshes the export daily; check the export's status in the Billing console (Data Exports)"
		return ch
	}
	ch.OK = true
	return ch
}
