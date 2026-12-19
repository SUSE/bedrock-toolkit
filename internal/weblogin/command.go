package weblogin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"
)

// Command is `web login` for a CLI.
type Command struct {
	// Profile returns the AWS profile to sign in with; "" means the SDK's default chain.
	Profile func() string
	// ResolveProfile, when set, resolves the AWS profile and may prompt or return an error.
	ResolveProfile func() (string, error)
	// ProfileHelp describes the default profile for --profile.
	ProfileHelp string
	// Load reads the credentials of a profile.
	Load func(ctx context.Context, profile string) (aws.Config, error)
	// Open opens a URL in the browser.
	Open func(url string) error
	// Client signs in; its zero value is the real one.
	Client Client
	// Getenv reads the environment; nil means os.Getenv.
	Getenv func(string) string
	// ResolveView, when set, returns the unsigned View to include in the login request.
	ResolveView func() (*View, error)
}

// Cobra returns `web` with its `login` subcommand. When profileFlag isn't nil, login gets its own
// --profile flag bound to it (for a CLI without a global one).
func (c *Command) Cobra(out io.Writer, profileFlag *string) *cobra.Command {
	web := &cobra.Command{Use: "web", Short: "Sign in to the fleet web app"}
	var noBrowser bool
	login := &cobra.Command{
		Use:   "login [URL]",
		Short: "Sign in to the fleet web app with your AWS identity",
		Long: `web login signs you in to the fleet web app (bedrock-fleet-web) with your AWS identity and opens
it in the browser. URL is the app's address; without it, $` + URLEnv + `.

It signs a request that asks AWS STS who you are, for this app only, once and for a few minutes,
and sends it to the app, which asks STS. Your AWS credentials never leave this computer.
The app then gives a one-time link, valid for 60 seconds, that signs the browser in.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			getenv := c.Getenv
			if getenv == nil {
				getenv = os.Getenv
			}
			raw := getenv(URLEnv)
			if len(args) == 1 {
				raw = args[0]
			}
			if raw == "" {
				return errors.New("which app? pass its URL, such as bedrock web login https://fleet.example.com, or set $" + URLEnv)
			}
			origin, err := Origin(raw)
			if err != nil {
				return err
			}
			var view *View
			if c.ResolveView != nil {
				if view, err = c.ResolveView(); err != nil {
					return err
				}
			}
			var prof string
			if c.ResolveProfile != nil {
				if prof, err = c.ResolveProfile(); err != nil {
					return err
				}
			} else if c.Profile != nil {
				prof = c.Profile()
			}
			cfg, err := c.Load(cmd.Context(), prof)
			if err != nil {
				return fmt.Errorf("loading AWS credentials: %w", err)
			}
			res, err := c.Client.LoginView(cmd.Context(), cfg, origin, view)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Signed in as %s\n", res.ARN)
			if res.Roles != "" {
				_, _ = fmt.Fprintf(out, "Access: %s\n", res.Roles)
			}
			if !noBrowser && c.Open != nil {
				if err := c.Open(res.URL); err == nil {
					_, _ = fmt.Fprintf(out, "Opened %s in your browser.\n", origin)
					return nil
				}
			}
			_, _ = fmt.Fprintf(out, "Open this link within 60 seconds to finish signing in:\n%s\n", res.URL)
			return nil
		},
	}
	login.Flags().BoolVar(&noBrowser, "no-browser", false, "print the sign-in link instead of opening the browser")
	if profileFlag != nil {
		login.Flags().StringVar(profileFlag, "profile", "", "AWS profile to sign in with (default: "+c.ProfileHelp+")")
	}
	web.AddCommand(login)
	return web
}
