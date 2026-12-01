// Package fleetcli implements bedrock-fleet, the central admin's and group readers' CLI: the
// report bucket, the fleet report, fleet groups and account admins.
package fleetcli

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/cliapp"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// App holds the global flags, the streams and fleet report's state.
type App struct {
	*cliapp.Base

	// fleetFormat is fleet report's --format: "" or text, csv or markdown.
	fleetFormat string
	// fleetHidden is how many removed setups fleet report left out.
	fleetHidden int
	// fleetPinned are the columns fleet report's text tables leave out because a filter fixes
	// them to one value (ACCOUNT and NAME with one --account, ID with one --id, PRODUCT with --product).
	fleetPinned []string
	// GroupsFile is where fleet group use saves groups; "" means
	// ~/.config/bedrock-admin/fleet-groups.json.
	GroupsFile string
	// Web signs in to the fleet web app for web login; nil means the real one.
	Web *weblogin.Command
}

// New returns an App on the process's streams.
func New(version string) *App {
	return &App{Base: cliapp.New(version)}
}

// Root builds the command tree.
func (a *App) Root() *cobra.Command {
	root := &cobra.Command{
		Use:   "bedrock-fleet",
		Short: "Collect the setups' reports centrally and read them",
		Long: `bedrock-fleet is for the central admin who collects reports from many setups (accounts and ids),
and for the admins who may read some of them.

  bedrock-fleet init      create the bucket other setups report to (bedrock-reports-<account>)
  bedrock-fleet report    show the latest report of every setup you may read
  bedrock-fleet show      show one setup: its configuration, usage and users
  bedrock-fleet group     let a group admin read a team's setups (add, remove, list, show, use)
  bedrock-fleet account   let account admins see their accounts in the web app (set, remove, list)
  bedrock-fleet web login sign in to the fleet web app (bedrock-fleet-web) with your AWS identity

Admins of the setups then add the report: section that fleet init prints to their bedrock.yaml and
run bedrock-admin apply. They can write their own account's reports only, and not read the
bucket (bedrock-admin usage shows their own setup). A group admin reads the setups of their groups,
read-only, through the group's S3 access point (bedrock-fleet group use). The central admin reads
everything. None of them needs a bedrock.yaml; they use --profile (or AWS_PROFILE): the central
account's for init and group add or remove, the reader's own otherwise.
With -f, they use the file's profile, and its region when the profile has none.
fleet init tags the bucket, so later the central admin's commands find it without --bucket or --region.

Exit codes: 0 ok, 1 error, 2 ran fine but found a problem (a --dry-run that would change something).`,
		Version: a.Version,
	}
	a.AddFlags(root.PersistentFlags(), "a bedrock.yaml whose profile and region to use (optional)")
	root.SetIn(a.In)
	root.SetOut(a.Out)
	root.SetErr(a.Err)
	root.AddCommand(a.commands()...)
	return root
}

// Main runs the CLI and returns the exit code.
func (a *App) Main(ctx context.Context, args []string) int {
	clock, err := fleet.EnvClock(os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintln(a.Err, "Error:", err)
		return 1
	}
	if clock != nil {
		a.Now = clock
		_, _ = fmt.Fprintf(a.Err, "Warning: %s is set: the clock reads %s, for tests only.\n", fleet.NowEnv, clock().UTC().Format(time.RFC3339))
	}
	root := a.Root()
	root.SetArgs(args)
	return cli.Run(ctx, root, a.Err)
}
