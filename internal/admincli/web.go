package admincli

import (
	"context"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/sso"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// webCmd is `bedrock-admin web login`: it signs an account or setup admin in to the fleet web app
// with the global --profile, -f / bedrock.yaml's profile, or the interactive profile picker.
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
			cfg, err := a.Load()
			if err != nil {
				return "", err
			}
			a.FileCfg = cfg
		} else if a.FileCfg == nil && a.Profile == "" && os.Getenv("AWS_PROFILE") == "" {
			if cfg, err := a.Load(); err == nil {
				a.FileCfg = cfg
			}
		}
		return a.ResolveProfile(a.FileCfg)
	}
	web := c.Cobra(a.Out, nil)
	web.Short = "Sign in to the web app"
	if login, _, err := web.Find([]string{"login"}); err == nil && login != nil {
		login.Long += `

Setup and account admins can sign in directly with bedrock-admin web login (interchangeable
with bedrock-fleet web login). Access requires either a central default account role
(bedrock-fleet account default) or an explicit account or group mapping.`
	}
	return web
}
