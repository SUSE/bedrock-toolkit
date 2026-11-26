package admincli

import (
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/fleetcli"
)

func (a *App) fleetCmd() *cobra.Command {
	return fleetcli.Command(a.Base, "fleet", "Create the central report bucket and read the setups' reports",
		"fleet runs the bedrock-fleet commands; see bedrock-fleet --help.")
}
