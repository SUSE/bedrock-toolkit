package admincli

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/sso"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

const noConfigWebLoginMsg = "bedrock-admin web login requires a bedrock.yaml: run it from a setup's directory (or pass -f <path>), or use bedrock-fleet web login for an account or fleet view"

// webCmd is `bedrock-admin web login`: it signs a setup admin in to the web app for the setup in
// bedrock.yaml, with the global --profile, -f / bedrock.yaml's profile, or the interactive profile picker.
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
	c.ResolveView = func() (*weblogin.View, error) {
		if a.FileCfg == nil {
			cfg, err := a.Load()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no config file") {
					return nil, errors.New(noConfigWebLoginMsg)
				}
				return nil, err
			}
			a.FileCfg = cfg
		}
		if a.FileCfg.Account == "" || a.FileCfg.ID == "" {
			return nil, errors.New(noConfigWebLoginMsg)
		}
		return &weblogin.View{Kind: weblogin.ViewSetup, Account: a.FileCfg.Account, ID: a.FileCfg.ID}, nil
	}
	web := c.Cobra(a.Out, nil)
	web.Short = "Sign in to the web app"
	if login, _, err := web.Find([]string{"login"}); err == nil && login != nil {
		login.Long += `

Opens only the setup from bedrock.yaml (no groups): its users and spend. Run it in the setup's
directory (or pass -f), or use bedrock-fleet web login for a group, account, or fleet view. Allowed
when your role is recorded by bedrock-admin apply for that setup (no extra configuration needed),
mapped to that single setup (bedrock-fleet account set <account>/<id>), a reader of a group covering
it, or a global admin. Whole-account and default account role grants use bedrock-fleet web login.
Narrowing to one setup is a view filter, not a security boundary, when several teams share one role.`
	}
	return web
}
