package usercli

import (
	"context"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsconf"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/sso"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// webCmd is `bedrock web login`: it signs in to the fleet web app with the personal role, whose
// My usage page shows the user's own spend.
func (a *App) webCmd() *cobra.Command {
	var profile string
	c := a.Web
	if c == nil {
		c = &weblogin.Command{
			Load: func(ctx context.Context, p string) (aws.Config, error) { return awsx.Load(ctx, p, "") },
			Open: sso.OpenBrowser,
		}
	}
	c.ProfileHelp = "$AWS_PROFILE, else the bedrock profile"
	c.ResolveProfile = func() (string, error) {
		if profile != "" {
			return profile, nil
		}
		if p := os.Getenv("AWS_PROFILE"); p != "" {
			return p, nil
		}
		if path, err := awsconf.Path(); err == nil {
			if file, err := awsconf.Read(path); err == nil && file.Profile(DefaultProfile) != nil {
				return DefaultProfile, nil
			}
		}
		if cli.HasAmbientCredentials() {
			return "", nil
		}
		profiles, err := awsconf.Discover()
		if err != nil {
			return "", err
		}
		if len(profiles) == 0 {
			return DefaultProfile, nil
		}
		if cli.HasDefaultProfile(profiles) {
			return "", nil
		}
		return cli.PickProfile(cli.ProfilePicker{
			In:          a.In,
			Err:         a.Err,
			Interactive: a.terminal(),
		}, cli.ProfileOptions(profiles))
	}
	c.ResolveView = func() (*weblogin.View, error) {
		return &weblogin.View{Kind: weblogin.ViewUser}, nil
	}
	web := c.Cobra(a.Out, &profile)
	if login, _, err := web.Find([]string{"login"}); err == nil && login != nil {
		login.Long += `

Opens My usage for your personal bedrock-user-<id>-<name> role. Setup and account admins should
use bedrock-admin web login; fleet and group admins should use bedrock-fleet web login.`
	}
	return web
}
