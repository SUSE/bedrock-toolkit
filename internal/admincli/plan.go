package admincli

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/pause"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/users"
)

// needsYes lists the targets of the changes apply makes only with --yes.
func needsYes(p *plan.Plan) []string {
	var out []string
	for _, it := range p.Items {
		if it.NeedsYes && it.Apply != nil {
			out = append(out, it.Target)
		}
	}
	return out
}

func accountConflicts(p *plan.Plan) []string {
	var out []string
	for _, it := range p.Items {
		if it.Section == "account" && it.Op == plan.Conflict {
			out = append(out, itemLabel(it))
		}
	}
	return out
}

// accountEnv is the account setup as this bedrock-admin wants it; plan, apply, doctor and uninstall
// must agree on it (the Lambda's settings include the version). out gets progress, or nil.
func (a *App) accountEnv(cfg *config.Config, c *awsx.Clients, out io.Writer) *account.Env {
	return &account.Env{C: c, Cfg: cfg, Out: out, Dir: ".", Version: a.Version, Now: a.Now}
}

// buildPlan observes the account and the users.
func (a *App) buildPlan(ctx context.Context, cfg *config.Config, c *awsx.Clients, noDelete bool) (*plan.Plan, error) {
	idLabel := cfg.Display()
	if idLabel != cfg.ID {
		idLabel = fmt.Sprintf("%s (AWS: %s)", idLabel, cfg.ID)
	}
	p := &plan.Plan{Header: fmt.Sprintf("%s: id %s, account %s, %s, %d users", cfg.Path, idLabel, c.Account, cfg.Region, len(cfg.Users))}
	a.Info("Reading the account setup...\n")
	acct := a.accountEnv(cfg, c, a.Err)
	items, err := acct.Plan(ctx)
	if err != nil {
		return nil, err
	}
	p.Add(items...)
	a.Info("Reading %d users...\n", len(cfg.Users))
	uitems, err := a.usersEnv(ctx, cfg, c).Plan(ctx, noDelete)
	if err != nil {
		return nil, err
	}
	p.Add(uitems...)
	p.Notes = a.otherIdleSetups(ctx, cfg, c)
	return p, nil
}

// otherIdleSetups notes the other setups in the account that are idle. It is best-effort: an error
// only drops the notes. Setups younger than fleet.IdleAfter are skipped without reading their users.
func (a *App) otherIdleSetups(ctx context.Context, cfg *config.Config, c *awsx.Clients) []string {
	infos, err := fleet.ListSetups(ctx, c.IAM)
	if err != nil {
		return nil
	}
	now := a.Time()
	var old []fleet.SetupInfo
	for _, s := range infos {
		if s.ID != cfg.ID && fleet.Idle(s.Created, time.Time{}, now) {
			old = append(old, s)
		}
	}
	if len(old) == 0 {
		return nil
	}
	a.Info("Reading %d other setups...\n", len(old))
	got, err := fleet.CollectSetups(ctx, old, func(id string) *pause.Manager { return users.NewPause(c, id) }, c.IAM, now)
	if err != nil {
		return nil
	}
	return idleNotes(cfg.ID, got)
}

func (a *App) showPlan(p *plan.Plan) error {
	if a.JSON {
		return plan.RenderJSON(a.Out, p)
	}
	plan.Render(a.Out, p, a.Quiet)
	return nil
}

func (a *App) planCmd() *cobra.Command {
	var noDelete bool
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Show what apply would change (read-only; exit 2 when there are changes)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.Load()
			if err != nil {
				return err
			}
			c, err := a.clients(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			p, err := a.buildPlan(cmd.Context(), cfg, c, noDelete)
			if err != nil {
				return err
			}
			if err := a.showPlan(p); err != nil {
				return err
			}
			if p.Changes() > 0 {
				return cli.Exit(cli.Problem)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&noDelete, "no-delete", false, "show removals as skipped")
	return cmd
}

// ApplyResult is one applied item in apply --json.
type ApplyResult struct {
	Section string   `json:"section"`
	Step    string   `json:"step,omitempty"`
	Target  string   `json:"target"`
	Op      plan.Op  `json:"op"`
	Details []string `json:"details,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// SetupCommand is a command to send a newly onboarded user.
type SetupCommand struct {
	Email   string `json:"email"`
	Command string `json:"command"`
}

// ApplyJSON is the apply --json output.
type ApplyJSON struct {
	Applied       []ApplyResult  `json:"applied"`
	Pending       []*plan.Item   `json:"pending"`
	SetupCommands []SetupCommand `json:"setup_commands"`
	Summary       string         `json:"summary"`
	Hint          string         `json:"hint,omitempty"`
}

func (a *App) applyCmd() *cobra.Command {
	var noDelete bool
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Make the account and the users match the file",
		Long: `apply creates what's missing and fixes what differs from the file. Removals (offboarded users)
and changes that recreate a budget action need --yes; --no-delete skips removals.

Exit 2 when something is still pending afterwards (for example a conflict, or a removal without --yes).`,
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
			p, err := a.buildPlan(ctx, cfg, c, noDelete)
			if err != nil {
				return err
			}
			if a.DryRun {
				if err := a.showPlan(p); err != nil {
					return err
				}
				if p.Changes() > 0 {
					return cli.Exit(cli.Problem)
				}
				return nil
			}
			if conflicts := accountConflicts(p); len(conflicts) > 0 {
				if !a.JSON {
					plan.Render(a.Out, p, true)
				}
				return &cli.ExitError{Code: cli.Problem, Err: fmt.Errorf("account setup has conflicts (%s); resolve them first, nothing was changed",
					strings.Join(conflicts, ", "))}
			}
			if needYes := needsYes(p); len(needYes) > 0 && !a.Yes {
				if !a.JSON {
					plan.Render(a.Out, p, true)
				}
				return &cli.ExitError{Code: cli.Error, Err: fmt.Errorf("these changes need --yes: %s (removals can be skipped with --no-delete); nothing was changed",
					strings.Join(needYes, ", "))}
			}
			err = a.apply(ctx, p, c.CallerArn, c.Account, func(ctx context.Context) []string {
				sets, _ := account.SSORoleNames(ctx, c.IAM)
				return sets
			})
			if applied(err) {
				a.sendReport(ctx, cfg, c, fleet.StatusActive, fleet.SourceApply, "")
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&noDelete, "no-delete", false, "skip removals (offboarded users)")
	return cmd
}

// awsNoise matches the SDK's request details in an error, such as
// "operation error S3: CreateBucket, https response error StatusCode: 409, RequestID: X, HostID: Y, api error ".
var awsNoise = regexp.MustCompile(`operation error [^,]+, https response error StatusCode: \d+, RequestID: [^,]*,( HostID: [^,]*,)? (api error )?`)

// shortAWSError drops the request details from an AWS SDK error; --json keeps the full text.
func shortAWSError(s string) string { return awsNoise.ReplaceAllString(s, "") }

func itemLabel(it *plan.Item) string {
	if it.Step != "" {
		return "Step " + it.Step + " " + it.Target
	}
	return it.Target
}

func isModelTestItem(it *plan.Item) bool {
	return it.Section == "account" && it.Step == "1.5" && strings.HasPrefix(it.Target, "model ")
}

func (a *App) apply(ctx context.Context, p *plan.Plan, callerArn, accountID string, ssoSetsFn func(context.Context) []string) error {
	out := ApplyJSON{Applied: []ApplyResult{}, Pending: []*plan.Item{}, SetupCommands: []SetupCommand{}}
	type failure struct{ label, err string }
	var failed []failure
	counts := map[plan.Op]int{}
	accountFailed := false
	modelAttempts, modelEmpty403 := 0, 0
	for _, it := range p.Items {
		if it.Apply == nil || !it.Op.Pending() {
			if it.Op.Pending() {
				out.Pending = append(out.Pending, it)
			}
			continue
		}
		if accountFailed && it.Section == "users" {
			it.Status = "not applied: the account setup failed; run apply again"
			out.Pending = append(out.Pending, it)
			continue
		}
		label := itemLabel(it)
		if !a.JSON {
			// A change, so --quiet prints it too.
			_, _ = fmt.Fprintf(a.Err, "%s %s: %s\n", symbol(it.Op), label, it.Summary())
		}
		r := ApplyResult{Section: it.Section, Step: it.Step, Target: it.Target, Op: it.Op, Details: it.Details}
		if isModelTestItem(it) {
			modelAttempts++
		}
		if err := it.Apply(ctx); err != nil {
			r.Error = err.Error()
			failed = append(failed, failure{label, shortAWSError(err.Error())})
			if !a.JSON {
				_, _ = fmt.Fprintf(a.Err, "    failed: %s\n", shortAWSError(err.Error()))
			}
			if isModelTestItem(it) {
				if awsx.IsEmptyAccessDenied(err) {
					modelEmpty403++
				}
			} else if it.Section == "account" {
				accountFailed = true
			}
		} else {
			counts[it.Op]++
			if it.Section == "users" && it.Op == plan.Create && it.SetupCommand != "" {
				out.SetupCommands = append(out.SetupCommands, SetupCommand{Email: it.Email, Command: it.SetupCommand})
			}
		}
		out.Applied = append(out.Applied, r)
	}
	if modelAttempts > 0 && modelEmpty403 == modelAttempts {
		var ssoSets []string
		if ssoSetsFn != nil {
			ssoSets = ssoSetsFn(ctx)
		}
		out.Hint = policyDeniedFix(callerArn, accountID, ssoSets)
	}
	var parts []string
	for _, c := range []struct {
		op   plan.Op
		text string
	}{{plan.Create, "created"}, {plan.Update, "changed"}, {plan.Delete, "removed"}} {
		if n := counts[c.op]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, c.text))
		}
	}
	switch {
	case len(parts) == 0 && len(failed) > 0:
		out.Summary = "Nothing changed."
	case len(parts) == 0:
		out.Summary = "Nothing to change."
	default:
		out.Summary = "Done: " + strings.Join(parts, ", ") + "."
	}
	if len(failed) > 0 {
		out.Summary += fmt.Sprintf(" %d failed.", len(failed))
	}
	if len(out.Pending) > 0 {
		out.Summary += fmt.Sprintf(" %d still pending.", len(out.Pending))
	}
	if a.JSON {
		if err := cli.WriteJSON(a.Out, out); err != nil {
			return err
		}
	} else {
		a.Printf("\n%s\n", out.Summary)
		if len(failed) > 0 {
			a.Printf("\nFailed:\n")
			for _, f := range failed {
				a.Printf("  %s\n    %s\n", f.label, f.err)
			}
		}
		if out.Hint != "" {
			a.Printf("\nHint:\n  %s\n", out.Hint)
		}
		if len(out.Pending) > 0 {
			a.Printf("\nPending:\n")
			for _, it := range out.Pending {
				a.Printf("  %s\n    %s\n", itemLabel(it), it.Status)
			}
		}
		var warned []*plan.Item
		for _, it := range p.Items {
			if len(it.Warnings) > 0 {
				warned = append(warned, it)
			}
		}
		if len(warned) > 0 {
			a.Printf("\nWarnings:\n")
			for _, it := range warned {
				a.Printf("  %s: %s\n", itemLabel(it), it.Status)
				for _, w := range it.Warnings {
					a.Printf("    %s\n", w)
				}
			}
		}
		if len(out.SetupCommands) > 0 {
			a.Printf("\nSend each new user their commands (IAM users also need their access key):\n")
			for _, s := range out.SetupCommands {
				a.Printf("  %s: %s\n", s.Email, s.Command)
			}
		}
	}
	if len(failed) > 0 {
		if a.JSON {
			return cli.Exit(cli.Error)
		}
		_, _ = fmt.Fprintln(a.Err)
		return &cli.ExitError{Code: cli.Error, Err: fmt.Errorf("%d failed; run apply again after fixing the cause", len(failed))}
	}
	if len(out.Pending) > 0 {
		return cli.Exit(cli.Problem)
	}
	return nil
}

func symbol(op plan.Op) string {
	switch op {
	case plan.Create:
		return "+"
	case plan.Update:
		return "~"
	case plan.Delete:
		return "-"
	}
	return "?"
}
