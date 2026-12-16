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
	return c.Cobra(a.Out, &profile)
}
