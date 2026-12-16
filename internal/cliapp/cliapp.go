// Package cliapp holds what the admin CLIs, bedrock-admin and bedrock-fleet, share: the global
// flags, the streams, the config file given with -f, the AWS profile and the admin-only connect.
package cliapp

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/pflag"

	"github.com/SUSE/bedrock-toolkit/internal/awsconf"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// Base holds the global flags and the streams.
type Base struct {
	File    string
	Profile string
	JSON    bool
	Yes     bool
	DryRun  bool
	Quiet   bool

	In       io.Reader
	Out, Err io.Writer
	Now      func() time.Time
	Version  string
	// Terminal reports whether In is interactive; nil checks In.
	Terminal func() bool

	// FileCfg is the file given with -f once ProfileClients read it, for its profile and region.
	FileCfg *config.Config

	// pickedProfile remembers an interactively chosen profile for the rest of the command.
	pickedProfile string
}

// New returns a Base on the process's streams.
func New(version string) *Base {
	return &Base{In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Now: time.Now, Version: version}
}

// IsTerminal reports whether In is an interactive terminal.
func (a *Base) IsTerminal() bool {
	if a.Terminal != nil {
		return a.Terminal()
	}
	return cli.IsTerminal(a.In)
}

// Interactive reports whether the CLI may prompt the user on a terminal.
func (a *Base) Interactive() bool {
	return !a.JSON && !a.Yes && a.IsTerminal()
}

// AddFlags adds the global flags; fileUsage describes -f.
func (a *Base) AddFlags(f *pflag.FlagSet, fileUsage string) {
	f.StringVarP(&a.File, "file", "f", "", fileUsage)
	f.StringVar(&a.Profile, "profile", "", "AWS profile (default: $AWS_PROFILE, then profile: in the file; prompts on a terminal when unset)")
	f.BoolVar(&a.JSON, "json", false, "print JSON")
	f.BoolVar(&a.Yes, "yes", false, "don't ask; allow removals")
	f.BoolVar(&a.DryRun, "dry-run", false, "show what would change and change nothing")
	f.BoolVar(&a.Quiet, "quiet", false, "print only changes and problems")
}

// Time is Now, else the wall clock.
func (a *Base) Time() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Printf prints to Out.
func (a *Base) Printf(format string, args ...any) {
	_, _ = fmt.Fprintf(a.Out, format, args...)
}

// Info prints progress that --json and --quiet leave out.
func (a *Base) Info(format string, args ...any) {
	if !a.JSON && !a.Quiet {
		_, _ = fmt.Fprintf(a.Err, format, args...)
	}
}

// Load finds, reads and validates the config file.
func (a *Base) Load() (*config.Config, error) {
	path, err := config.Find(a.File)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(path)
	if err == nil && cfg.LegacyBlock != nil {
		_, _ = fmt.Fprintf(a.Err, "warning: %s: block_direct_calls is no longer used; blocking direct model calls moved to bedrock-admin block. Remove it from the file.\n", path)
	}
	return cfg, err
}

// ProfileFor picks the AWS profile: --profile, then $AWS_PROFILE (left to the SDK), then the file,
// then any profile already selected interactively during this command.
func (a *Base) ProfileFor(cfg *config.Config) string {
	if a.Profile != "" {
		return a.Profile
	}
	if os.Getenv("AWS_PROFILE") != "" {
		return ""
	}
	if cfg != nil && cfg.Profile != "" {
		return cfg.Profile
	}
	return a.pickedProfile
}

// ResolveProfile resolves the AWS profile for a command. When --profile, $AWS_PROFILE, profile: in
// cfg, ambient environment credentials and [default] are all absent and configured profiles exist,
// it prompts on Err in interactive mode (caching the choice for subsequent calls in the same
// command) or returns an error listing the configured profiles in non-interactive mode.
func (a *Base) ResolveProfile(cfg *config.Config) (string, error) {
	if p := a.ProfileFor(cfg); p != "" {
		return p, nil
	}
	if os.Getenv("AWS_PROFILE") != "" || cli.HasAmbientCredentials() {
		return "", nil
	}
	profiles, err := awsconf.Discover()
	if err != nil {
		return "", err
	}
	if len(profiles) == 0 || cli.HasDefaultProfile(profiles) {
		return "", nil
	}
	chosen, err := cli.PickProfile(cli.ProfilePicker{
		In:          a.In,
		Err:         a.Err,
		Interactive: a.Interactive(),
	}, adminProfileOptions(profiles))
	if err != nil {
		return "", err
	}
	a.pickedProfile = chosen
	return chosen, nil
}

// adminProfileOptions formats profiles for admin/fleet selection, placing non-personal profiles
// first and marking personal Bedrock user role profiles clearly.
func adminProfileOptions(profiles []awsconf.ProfileInfo) []cli.ProfileOption {
	var normal, personal []cli.ProfileOption
	for _, p := range profiles {
		label := p.Summary()
		if isPersonalBedrockRole(p.RoleArn) {
			if label != "" {
				label += ", personal Bedrock role"
			} else {
				label = "personal Bedrock role"
			}
			personal = append(personal, cli.ProfileOption{Name: p.Name, Label: label})
		} else {
			normal = append(normal, cli.ProfileOption{Name: p.Name, Label: label})
		}
	}
	return append(normal, personal...)
}

func isPersonalBedrockRole(roleArn string) bool {
	if roleArn == "" {
		return false
	}
	kind, name := callerName(roleArn)
	if kind != "role" {
		return false
	}
	_, _, ok := policy.SplitUserRole(name)
	return ok
}

// ProfileRegion is the admin profile's own region.
func (a *Base) ProfileRegion(ctx context.Context, cfg *config.Config) string {
	c, err := awsx.Load(ctx, a.ProfileFor(cfg), "")
	if err != nil {
		return ""
	}
	return c.Region
}

// ProfileClients connects to the profile's account, for commands that need no bedrock.yaml. A file
// given with -f supplies the profile and, when the profile has none, the region. The clients use
// us-east-1 when nothing gives a region.
func (a *Base) ProfileClients(ctx context.Context, region string) (*awsx.Clients, error) {
	if a.File != "" {
		cfg, err := a.Load()
		if err != nil {
			return nil, err
		}
		a.FileCfg = cfg
	}
	if _, err := a.ResolveProfile(a.FileCfg); err != nil {
		return nil, err
	}
	return a.Connect(ctx, a.FileCfg, a.ClientRegion(ctx, region), "")
}

// ClientRegion is region, else FileRegion, else us-east-1.
func (a *Base) ClientRegion(ctx context.Context, region string) string {
	if region == "" {
		region = a.FileRegion(ctx)
	}
	if region == "" {
		region = "us-east-1"
	}
	return region
}

// FileRegion is the profile's region, else the region of the file given with -f.
func (a *Base) FileRegion(ctx context.Context) string {
	if r := a.ProfileRegion(ctx, a.FileCfg); r != "" {
		return r
	}
	if a.FileCfg != nil {
		return a.FileCfg.Region
	}
	return ""
}
