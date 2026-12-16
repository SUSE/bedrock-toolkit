// Package usercli is the bedrock user CLI: setup writes the personal role profile, doctor checks it, claude tests Claude Code, usage shows the user's own spend and models the models the user may call.
package usercli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/SUSE/bedrock-toolkit/internal/awsconf"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
	"github.com/SUSE/bedrock-toolkit/internal/sso"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
	"github.com/SUSE/bedrock-toolkit/internal/users"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// DefaultProfile is the profile setup writes.
const DefaultProfile = "bedrock"

// SSOProfile is the SSO profile configure sso creates.
const SSOProfile = "bedrock-sso"

// AWS is what the user CLI calls in AWS.
type AWS interface {
	// Identity returns the caller ARN of a profile.
	Identity(ctx context.Context, profile string) (string, error)
	// AssumeRole assumes roleArn with the credentials of profile.
	AssumeRole(ctx context.Context, profile, roleArn, session string) error
	// Invoke makes the smallest model call with a profile.
	Invoke(ctx context.Context, profile, region, model string) error
	// WebSearchURL returns the web search gateway's MCP URL, or "" when the admin hasn't enabled it.
	WebSearchURL(ctx context.Context, profile, region string) (string, error)
	// WebSearch checks the gateway with tools/list, or with one real search when search is true.
	WebSearch(ctx context.Context, profile, region, url string, search bool) error
	// Budget reads the user's own budget, pause threshold and pause state with their personal role.
	Budget(ctx context.Context, profile, account, role, budget string) (Budget, error)
	// UsageFiles reads the personal role's daily usage files of months, where its usage tag points;
	// months without a file are missing from the map.
	UsageFiles(ctx context.Context, profile, role string, months []string) (map[string]*usage.UserFile, error)
	// RolePolicy reads the personal role's own invoke policy, decoded.
	RolePolicy(ctx context.Context, profile, role string) (string, error)
	// UserEmail reads the owner tag of the IAM user a profile signs in as.
	UserEmail(ctx context.Context, profile, user string) (string, error)
}

// App holds the CLI's settings and streams.
type App struct {
	Version  string
	In       io.Reader
	Out, Err io.Writer
	AWS      AWS
	// Terminal reports whether In is interactive; nil means check In.
	Terminal func() bool
	JSON     bool
	// Claude runs the claude CLI; nil means the real one.
	Claude ClaudeRunner
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Login signs in for the login command; nil means the real sign-in.
	Login *sso.Login
	// Web signs in to the fleet web app for web login; nil means the real one.
	Web *weblogin.Command
}

// New returns the CLI with the real AWS calls and the process streams.
func New(version string) *App {
	return &App{Version: version, In: os.Stdin, Out: os.Stdout, Err: os.Stderr, AWS: sdkAWS{}}
}

// Main runs the CLI and returns the exit code.
func (a *App) Main(ctx context.Context, args []string) int {
	root := a.Root()
	root.SetArgs(args)
	return cli.Run(ctx, root, a.Err)
}

func (a *App) printf(format string, args ...any) { fmt.Fprintf(a.Out, format, args...) }

func (a *App) terminal() bool {
	if a.Terminal != nil {
		return a.Terminal()
	}
	return cli.IsTerminal(a.In)
}

// Root returns the root command.
func (a *App) Root() *cobra.Command {
	root := &cobra.Command{
		Use:   "bedrock",
		Short: "Set up and check your personal Amazon Bedrock profile",
		Long: `bedrock sets up the AWS profile of your personal Bedrock role, the one that counts toward your
monthly budget, and checks that it works.

  bedrock configure sso         (or configure access-key for an IAM user; once)
  bedrock login                 (when the SSO session expired)
  bedrock setup
  bedrock claude       (tests Claude Code, prints its settings)
  bedrock usage        (this month's spend against your budget)
  bedrock web login    (opens your usage in the fleet web app, when your company runs one)

Exit codes: 0 ok, 1 error, 2 a check failed.`,
		Version: a.Version,
	}
	root.SetIn(a.In)
	root.SetOut(a.Out)
	root.SetErr(a.Err)
	root.AddCommand(a.configureCmd(), a.loginCmd(), a.setupCmd(), a.doctorCmd(), a.claudeCmd(), a.usageCmd(), a.modelsCmd(), a.whoamiCmd(), a.webCmd())
	return root
}

type setupFlags struct {
	srcProfile, roleArn, region, defRegion, profile, id, email string
	yes                                                        bool
}

func (a *App) setupCmd() *cobra.Command {
	var f setupFlags
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Write the bedrock profile in ~/.aws/config, then run doctor",
		Long: `setup writes the [profile bedrock] block in ~/.aws/config (or $AWS_CONFIG_FILE).

It reads your identity to find the account and your email, derives your personal role
(arn:aws:iam::<account>:role/bedrock-users/<id>/bedrock-user-<id>-<name>),
sets role_session_name to your email and takes the region from the profile you sign in with.

You sign in with SSO or, when your admin onboarded your IAM user, with its access key: create that
profile first with bedrock configure sso or bedrock configure access-key, and pass it with
--source-profile (default: the only SSO profile). With an access key, setup reads your email from
the IAM user's tags. Your admin sends the commands with your --id (or --role-arn) and, when needed,
--region. Run again without them, setup takes them from the existing profile.

Before writing, setup checks that you can use the role: a wrong --id, or a user not onboarded
yet, leaves the profile unchanged. The previous file is kept as config.bak; an existing profile is
replaced only after asking (or with --yes).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.setup(cmd.Context(), f) },
	}
	fl := cmd.Flags()
	fl.StringVar(&f.srcProfile, "source-profile", "", "profile you sign in with: SSO or your IAM user's access key (default: the only SSO profile)")
	fl.StringVar(&f.srcProfile, "sso-profile", "", "same as --source-profile")
	_ = fl.MarkHidden("sso-profile")
	fl.StringVar(&f.email, "email", "", "your email, when you sign in as an IAM user (default: read from the IAM user's tags)")
	fl.StringVar(&f.roleArn, "role-arn", "", "personal role ARN, when your admin gave you one")
	fl.StringVar(&f.id, "id", "", "id of your admin's setup (required unless --role-arn)")
	fl.StringVar(&f.region, "region", "", "Bedrock region (default: the SSO profile's region)")
	fl.StringVar(&f.defRegion, "default-region", "", "region to use when neither --region nor the sign-in profile sets one")
	fl.StringVar(&f.profile, "profile-name", DefaultProfile, "name of the profile to write")
	fl.BoolVarP(&f.yes, "yes", "y", false, "replace an existing profile without asking")
	return cmd
}

func (a *App) setup(ctx context.Context, f setupFlags) error {
	if f.id != "" && !config.ValidID(f.id) {
		return fmt.Errorf("--id %q: must be 1-20 lowercase letters and digits (single '-' or '_' separators allowed)", f.id)
	}
	path, err := awsconf.Path()
	if err != nil {
		return err
	}
	file, err := awsconf.Read(path)
	if err != nil {
		return err
	}
	if f.id == "" && f.roleArn == "" {
		old := file.Profile(f.profile)
		if old == nil || old.Keys["role_arn"] == "" {
			return errors.New("no --id: pass the id of your admin's setup, as in the bedrock setup command your admin sent")
		}
		if f.id = setupID(old.Keys["role_arn"]); f.id == "" {
			f.roleArn = old.Keys["role_arn"]
		}
		reuse := "--id " + f.id
		if f.id == "" {
			reuse = "its role_arn"
		}
		a.printf("Using %s from profile %s.\n\n", reuse, f.profile)
	}
	p := cli.NewPrompter(a.In, a.Out)

	src, err := a.signInProfile(file, path, f, p)
	if err != nil {
		return err
	}
	region := f.region
	if region == "" {
		if s := file.Profile(src); s != nil {
			region = s.Keys["region"]
		}
	}
	if region == "" && f.defRegion != "" && !a.terminal() {
		region = f.defRegion
	}
	if region == "" {
		if !a.terminal() {
			return fmt.Errorf("profile %s has no region: pass --region (your admin knows the Bedrock region)", src)
		}
		def := f.defRegion
		if def == "" {
			def = "us-west-2"
		}
		if region, err = p.Ask("Bedrock region", def); err != nil {
			return err
		}
	}

	if !config.Supported(region) {
		a.printf("Note: %s is outside the US and EU, so it has no built-in models (only models your admin\n"+
			"allows for this region, such as global. profiles, work here). Use --region us-east-1 or\n"+
			"--region eu-central-1 for the built-in models.\n\n", region)
	}

	arn, err := a.AWS.Identity(ctx, src)
	if err != nil {
		return fmt.Errorf("reading your identity with profile %s: %w\n%s", src, err, signInFix(file, src))
	}
	id, err := parseIdentity(arn)
	if err != nil {
		return err
	}
	account, email := id.account, id.email
	if id.iamUser != "" {
		if email, err = a.iamUserEmail(ctx, src, id.iamUser, f.email); err != nil {
			return err
		}
	}
	roleArn := f.roleArn
	if roleArn == "" {
		canonID := config.CanonicalID(f.id)
		roleArn = policy.UserRoleArn(account, canonID, policy.UserRoleName(canonID, config.NameFromEmail(email)))
	}
	if err := a.AWS.AssumeRole(ctx, src, roleArn, email); err != nil {
		if !awsx.IsAccessDenied(err) {
			return fmt.Errorf("checking %s: %w", roleArn, short(err))
		}
		check := "--id " + f.id
		if f.roleArn != "" {
			check = "--role-arn"
		}
		onboard := email
		if id.iamUser != "" {
			onboard += " with iam_user: " + id.iamUser
		}
		return fmt.Errorf("you can't use %s, so the profile is unchanged.\n"+
			"Check %s against the bedrock setup command your admin sent. If it matches, ask your admin to onboard %s\n"+
			"(a new user can use the role a minute or so after apply)", roleArn, check, onboard)
	}
	kvs := []awsconf.KV{{Key: "role_arn", Value: roleArn}, {Key: "source_profile", Value: src},
		{Key: "role_session_name", Value: email}, {Key: "region", Value: region}}

	if old := file.Profile(f.profile); old != nil {
		if same(old, kvs) {
			a.printf("Profile %s in %s is already set up.\n\n", f.profile, path)
			return a.runDoctor(ctx, f.profile, nil)
		}
		a.printf("%s already has a %s profile:\n\n  %s\n\nIt becomes:\n\n  %s\n\n", path, f.profile,
			strings.Join(file.Lines[old.Start:old.End], "\n  "), strings.Join(awsconf.Block(f.profile, kvs), "\n  "))
		if !f.yes {
			if !a.terminal() {
				return errors.New("the profile exists: run again with --yes to replace it")
			}
			ok, err := p.Confirm("Replace it?")
			if err != nil {
				return err
			}
			if !ok {
				return cli.Exit(cli.Error)
			}
		}
	}
	file.SetProfile(f.profile, kvs)
	backup, err := file.Write(path)
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	a.printf("Wrote profile %s to %s", f.profile, path)
	if backup != "" {
		a.printf(" (previous file: %s)", backup)
	}
	a.printf(":\n\n  %s\n\n", strings.Join(awsconf.Block(f.profile, kvs), "\n  "))
	return a.runDoctor(ctx, f.profile, nil)
}

// iamUserEmail is the email of an IAM user: --email, else its owner tag.
func (a *App) iamUserEmail(ctx context.Context, profile, user, flag string) (string, error) {
	email := flag
	if email == "" {
		var err error
		if email, err = a.AWS.UserEmail(ctx, profile, user); err != nil {
			return "", fmt.Errorf("reading your email from the tags of IAM user %s: %w\n"+
				"Ask your admin to onboard you with iam_user: %s, or pass --email", user, short(err), user)
		}
		if email == "" {
			return "", fmt.Errorf("IAM user %s has no %s tag: ask your admin to onboard you with iam_user: %s, or pass --email",
				user, policy.OwnerTag, user)
		}
	}
	if !config.IsEmail(email) {
		return "", fmt.Errorf("--email %q: not an email", email)
	}
	return email, nil
}

// KeyProfile is the credentials-file profile configure access-key writes by default.
const KeyProfile = users.KeyProfile

var (
	accessKeyIDRe = regexp.MustCompile(`^AKIA[A-Z0-9]{16}$`)
	secretKeyRe   = regexp.MustCompile(`^[A-Za-z0-9/+=]{40}$`)
)

// writeAccessKey asks for an access key and writes it to the credentials file as profile name
// (default KeyProfile).
func (a *App) writeAccessKey(name string, p *cli.Prompter) (string, error) {
	if name == "" {
		name = KeyProfile
	}
	id, err := p.Ask("Access key ID of your IAM user", "")
	if err != nil {
		return "", err
	}
	if !accessKeyIDRe.MatchString(id) {
		return "", errors.New("not an access key ID (AKIA followed by 16 letters and digits)")
	}
	var secret string
	if f, ok := a.In.(*os.File); ok && a.terminal() && term.IsTerminal(int(f.Fd())) {
		_, _ = fmt.Fprint(a.Out, "Secret access key (not shown): ")
		b, err := term.ReadPassword(int(f.Fd()))
		_, _ = fmt.Fprintln(a.Out)
		if err != nil {
			return "", fmt.Errorf("reading the secret access key: %w", err)
		}
		secret = strings.TrimSpace(string(b))
	} else if secret, err = p.Ask("Secret access key", ""); err != nil {
		return "", err
	}
	if !secretKeyRe.MatchString(secret) {
		return "", errors.New("not a secret access key (40 letters, digits and /+=)")
	}
	path, err := awsconf.CredentialsPath()
	if err != nil {
		return "", err
	}
	file, err := awsconf.Read(path)
	if err != nil {
		return "", err
	}
	file.SetSection(name, []awsconf.KV{{Key: "aws_access_key_id", Value: id}, {Key: "aws_secret_access_key", Value: secret}})
	if _, err := file.Write(path); err != nil {
		return "", fmt.Errorf("writing %s: %w", path, err)
	}
	a.printf("\nWrote access key %s to %s as profile %s.\n\n", id, path, name)
	return name, nil
}

func (a *App) signInProfile(file *awsconf.File, path string, f setupFlags, _ *cli.Prompter) (string, error) {
	if f.srcProfile != "" {
		// An access key profile may be only in the credentials file; reading the identity checks it.
		return f.srcProfile, nil
	}
	cands := slices.DeleteFunc(file.SSOProfiles(), func(s string) bool { return s == f.profile })
	if len(cands) == 1 {
		return cands[0], nil
	}
	all, _ := awsconf.Discover()
	byName := map[string]awsconf.ProfileInfo{}
	for _, info := range all {
		byName[info.Name] = info
	}
	interactive := a.terminal() && !f.yes
	if len(cands) > 1 {
		if !interactive {
			return "", fmt.Errorf("several SSO profiles in %s (%s): pass --source-profile", path, strings.Join(cands, ", "))
		}
		opts := make([]cli.ProfileOption, len(cands))
		for i, name := range cands {
			opts[i] = cli.ProfileOption{Name: name, Label: byName[name].Summary()}
		}
		return cli.PickProfile(cli.ProfilePicker{
			In:          a.In,
			Err:         a.Err,
			Interactive: true,
			Heading:     "Configured SSO profiles:",
			Question:    "Profile you sign in with (number or name)",
			Flag:        "--source-profile",
		}, opts)
	}
	if interactive {
		var sourceOpts []cli.ProfileOption
		for _, info := range all {
			if info.Name == f.profile || isPersonalBedrockRole(info.RoleArn) {
				continue
			}
			sourceOpts = append(sourceOpts, cli.ProfileOption{Name: info.Name, Label: info.Summary()})
		}
		if len(sourceOpts) > 0 {
			return cli.PickProfile(cli.ProfilePicker{
				In:          a.In,
				Err:         a.Err,
				Interactive: true,
				Heading:     "Configured AWS profiles:",
				Question:    "Profile you sign in with (number or name)",
				Flag:        "--source-profile",
			}, sourceOpts)
		}
	}
	return "", fmt.Errorf("no SSO profile in %s: create it with bedrock configure sso (in the commands your admin sent), or pass --source-profile", path)
}

// resolveBedrockProfile preserves the default "bedrock" profile when it exists (or when the user
// passed --profile-name). If "bedrock" does not exist but other personal Bedrock role profiles are
// configured, it lets the user pick one on a terminal (or lists them when non-interactive). If no
// personal Bedrock profiles exist at all, it returns profile unchanged so commands show the normal
// bedrock setup guidance.
func (a *App) resolveBedrockProfile(profile string, flagChanged bool) (string, error) {
	if flagChanged {
		return profile, nil
	}
	path, err := awsconf.Path()
	if err != nil {
		return profile, nil
	}
	file, err := awsconf.Read(path)
	if err != nil || file.Profile(profile) != nil {
		return profile, nil
	}
	var opts []cli.ProfileOption
	for _, info := range awsconf.Profiles(file, nil) {
		if isPersonalBedrockRole(info.RoleArn) {
			opts = append(opts, cli.ProfileOption{Name: info.Name, Label: info.Summary()})
		}
	}
	if len(opts) == 0 {
		return profile, nil
	}
	return cli.PickProfile(cli.ProfilePicker{
		In:          a.In,
		Err:         a.Err,
		Interactive: a.terminal() && !a.JSON,
		Heading:     "Configured Bedrock profiles:",
		Question:    "Select Bedrock profile (number or name)",
		Flag:        "--profile-name",
	}, opts)
}

func isPersonalBedrockRole(roleArn string) bool {
	if roleArn == "" {
		return false
	}
	parts := strings.SplitN(roleArn, ":", 6)
	if len(parts) != 6 || parts[2] != "iam" {
		return false
	}
	res := strings.TrimPrefix(parts[5], "role")
	role := res[strings.LastIndex(res, "/")+1:]
	id, _, ok := policy.SplitUserRole(role)
	return ok && res == policy.UserPath(id)+role
}

func same(s *awsconf.Section, kvs []awsconf.KV) bool {
	if len(s.Keys) != len(kvs) {
		return false
	}
	for _, kv := range kvs {
		if s.Keys[kv.Key] != kv.Value {
			return false
		}
	}
	return true
}

// identity is who a profile signs in as: an SSO login (email set) or an IAM user (iamUser set).
type identity struct{ account, email, iamUser string }

// parseIdentity reads an SSO login's session name (its email) from an assumed-role ARN, or the IAM
// user name from a user ARN.
func parseIdentity(arn string) (identity, error) {
	parts := strings.Split(arn, ":")
	if len(parts) >= 6 && strings.HasPrefix(parts[5], "user/") {
		return identity{account: parts[4], iamUser: parts[5][strings.LastIndex(parts[5], "/")+1:]}, nil
	}
	if len(parts) < 6 || !strings.HasPrefix(parts[5], "assumed-role/") {
		return identity{}, fmt.Errorf("signed in as %s: sign in with bedrock login, or use your IAM user's access key", arn)
	}
	email := awsx.Identity(arn)
	if !config.IsEmail(email) {
		return identity{}, fmt.Errorf("signed in as %s: the session name is not an email, so this is not an SSO login", arn)
	}
	return identity{account: parts[4], email: email}, nil
}

// signInFix tells how to get credentials for a profile: sign in, or check its access key.
func signInFix(file *awsconf.File, profile string) string {
	if s := file.Profile(profile); s != nil && s.IsSSO() {
		return "Sign in first: " + loginCommand(profile)
	}
	return "Check the access key of profile " + profile + " (bedrock configure access-key --profile-name " + profile + " writes it again), or sign in with SSO"
}

func loginCommand(profile string) string {
	return "bedrock login --profile " + profile
}

// setupID is the setup id in a personal role ARN that setup --id builds
// (role/bedrock-users/<id>/bedrock-user-<id>-<name>), or "" for any other ARN.
func setupID(roleArn string) string {
	_, rest, ok := strings.Cut(roleArn, ":role"+policy.UsersPath)
	if !ok {
		return ""
	}
	id, role, ok := strings.Cut(rest, "/")
	if !ok || !config.ValidID(id) || !strings.HasPrefix(role, policy.UserRoleName(id, "")) {
		return ""
	}
	return id
}

// setupArgs is the bedrock setup command that writes the profile with roleArn again.
func setupArgs(roleArn, profile string) string {
	cmd := "bedrock setup --id " + setupID(roleArn)
	if setupID(roleArn) == "" {
		cmd = "bedrock setup --role-arn " + roleArn
	}
	if profile != DefaultProfile {
		cmd += " --profile-name " + profile
	}
	return cmd
}
