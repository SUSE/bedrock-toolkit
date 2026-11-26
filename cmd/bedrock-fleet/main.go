// Command bedrock-fleet collects the setups' reports in a central bucket and reads them: the
// central admin's and group readers' CLI.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/SUSE/bedrock-toolkit/internal/fleetcli"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := fleetcli.New(version).Main(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
