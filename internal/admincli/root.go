// Package admincli implements the bedrock-admin commands.
package admincli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/cliapp"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/sso"
	"github.com/SUSE/bedrock-toolkit/internal/users"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// App holds the global flags and the streams.
type App struct {
	*cliapp.Base

	// Login signs in for the login command; nil means the real sign-in.
	Login *sso.Login
	// Web signs in to the fleet web app; nil means the real sign-in.
	Web *weblogin.Command
	// Identity returns the caller ARN of a profile for whoami; nil means STS.
	Identity func(ctx context.Context, profile string) (string, error)
}

// New returns an App on the process's streams.
func New(version string) *App {
	return &App{Base: cliapp.New(version)}
}

// Root builds the command tree.
func (a *App) Root() *cobra.Command {
	root := &cobra.Command{
		Use:   "bedrock-admin",
		Short: "Set up Amazon Bedrock for a team and manage per-person spending limits",
		Long: `bedrock-admin sets up an AWS account for Amazon Bedrock and manages each user's personal role,
monthly limit and pause, all from one file, bedrock.yaml.

  bedrock-admin plan      show what apply would change (exit 2 when there are changes)
  bedrock-admin apply     make the account and the users match the file
  bedrock-admin usage     where the Bedrock money went
  bedrock-admin users     who is onboarded, set up and paused

Config file: -f, then $BEDROCK_ADMIN_CONFIG, then ./bedrock.yaml, then ~/.config/bedrock-admin/bedrock.yaml.

Exit codes: 0 ok, 1 error, 2 ran fine but found a problem (plan has changes, doctor found an issue,
usage found untracked spend).`,
		Version: a.Version,
	}
	a.AddFlags(root.PersistentFlags(), "config file (default: $BEDROCK_ADMIN_CONFIG, ./bedrock.yaml, ~/.config/bedrock-admin/bedrock.yaml)")
	root.SetIn(a.In)
	root.SetOut(a.Out)
	root.SetErr(a.Err)
	root.AddCommand(a.planCmd(), a.applyCmd(), a.exportCmd(), a.configureCmd(), a.doctorCmd(), a.uninstallCmd(), a.moveCmd(),
		a.pauseCmd(), a.unpauseCmd(), a.usageCmd(), a.usersCmd(), a.setupsCmd(), a.modelsCmd(), a.blockCmd(), a.loginCmd(), a.webCmd(), a.whoamiCmd())
	return root
}

// Main runs the CLI and returns the exit code.
func (a *App) Main(ctx context.Context, args []string) int {
	root := a.Root()
	root.SetArgs(args)
	code := cli.Run(ctx, root, a.Err)
	if code != 0 && len(args) > 0 && args[0] == "fleet" {
		_, _ = fmt.Fprintln(a.Err, "fleet moved to bedrock-fleet: run bedrock-fleet "+strings.Join(args[1:], " "))
	}
	return code
}

// clients connects to the config's account and region.
func (a *App) clients(ctx context.Context, cfg *config.Config) (*awsx.Clients, error) {
	return a.Connect(ctx, cfg, cfg.Region, cfg.Account)
}

func (a *App) usersEnv(ctx context.Context, cfg *config.Config, c *awsx.Clients) *users.Env {
	return &users.Env{C: c, Cfg: cfg, Pause: users.NewPause(c, cfg.ID), Out: a.Err, Now: a.Now, ProfileRegion: a.ProfileRegion(ctx, cfg)}
}
