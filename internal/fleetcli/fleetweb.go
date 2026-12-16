package fleetcli

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/sso"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// webCmd is `bedrock-fleet web login`: it signs an admin in to the fleet web app with the global
// --profile (or -f's profile).
func (a *App) webCmd() *cobra.Command {
	c := a.Web
	if c == nil {
		c = &weblogin.Command{
			Load: func(ctx context.Context, p string) (aws.Config, error) { return awsx.Load(ctx, p, "") },
			Open: sso.OpenBrowser,
		}
	}
	c.ResolveProfile = func() (string, error) {
		if a.File != "" && a.FileCfg == nil {
			if cfg, err := a.Load(); err == nil {
				a.FileCfg = cfg
			}
		}
		return a.ResolveProfile(a.FileCfg)
	}
	return c.Cobra(a.Out, nil)
}
