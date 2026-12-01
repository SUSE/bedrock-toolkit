package usercli

import (
	"context"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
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
	c.Profile = func() string {
		if profile != "" {
			return profile
		}
		if p := os.Getenv("AWS_PROFILE"); p != "" {
			return p
		}
		return DefaultProfile
	}
	return c.Cobra(a.Out, &profile)
}
