package usercli

import (
	"cmp"
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcorecontrol"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	rtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsconf"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/pause"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
	"github.com/SUSE/bedrock-toolkit/internal/websearch"
)

func (a *App) doctorCmd() *cobra.Command {
	var profile string
	var models []string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check your SSO sign-in, the bedrock profile, your personal role and test calls to your models",
		Long: `doctor checks, in order: the bedrock profile in ~/.aws/config, your SSO sign-in, that your
SSO login may use your personal role, the personal role itself and a test call to each model
(by default every model your personal role allows that the profile's region can call, as bedrock
models lists them: the models your admin listed and the built-in models, us. in the US and eu. in
the EU; with --model, only those).
It prints the fix for each failed check and exits 2 when one failed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := a.resolveBedrockProfile(profile, cmd.Flags().Changed("profile-name"))
			if err != nil {
				return err
			}
			return a.runDoctor(cmd.Context(), p, models)
		},
	}
	cmd.Flags().StringVar(&profile, "profile-name", DefaultProfile, "profile to check")
	cmd.Flags().StringArrayVar(&models, "model", nil, "model to test (repeatable)")
	cmd.Flags().BoolVar(&a.JSON, "json", false, "print the checks as JSON")
	return cmd
}

func (a *App) runDoctor(ctx context.Context, profile string, models []string) error {
	return cli.PrintChecks(a.Out, a.doctor(ctx, profile, models), a.JSON, false)
}

func (a *App) doctor(ctx context.Context, profile string, models []string) []cli.Check {
	var out []cli.Check
	path, err := awsconf.Path()
	if err != nil {
		return append(out, cli.Check{Name: "profile", Detail: err.Error()})
	}
	file, err := awsconf.Read(path)
	if err != nil {
		return append(out, cli.Check{Name: "profile", Detail: err.Error()})
	}
	s := file.Profile(profile)
	if s == nil {
		return append(out, cli.Check{Name: "profile", Detail: fmt.Sprintf("no profile %s in %s", profile, path),
			Fix: "run the bedrock setup command your admin sent (bedrock setup --id <id>)"})
	}
	var missing []string
	for _, k := range []string{"role_arn", "source_profile", "role_session_name", "region"} {
		if s.Keys[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		fix := setupArgs(s.Keys["role_arn"], profile) + " --yes"
		if s.Keys["role_arn"] == "" {
			fix = "run the bedrock setup command your admin sent, with --yes"
		}
		return append(out, cli.Check{Name: "profile", Detail: "missing " + strings.Join(missing, ", "), Fix: fix})
	}
	for k, v := range s.Keys {
		if strings.Contains(v, " #") || strings.Contains(v, " ;") {
			return append(out, cli.Check{Name: "profile", Detail: k + " has a comment at the end of the line",
				Fix: "put comments on their own line, or run " + setupArgs(s.Keys["role_arn"], profile) + " --yes"})
		}
	}
	roleArn, src, session, region := s.Keys["role_arn"], s.Keys["source_profile"], s.Keys["role_session_name"], s.Keys["region"]
	rerun := setupArgs(roleArn, profile)
	out = append(out, cli.Check{Name: "profile", OK: true, Detail: fmt.Sprintf("%s in %s", profile, path)})

	signIn := "SSO sign-in"
	if s := file.Profile(src); s == nil || !s.IsSSO() {
		signIn = "sign-in"
	}
	arn, err := a.AWS.Identity(ctx, src)
	if err != nil {
		fix := loginCommand(src)
		if signIn != "SSO sign-in" {
			fix = "check the access key of profile " + src + " (bedrock configure access-key --profile-name " + src + " writes it again)"
		}
		return append(out, cli.Check{Name: signIn, Detail: fmt.Sprintf("profile %s: %v", src, short(err)), Fix: fix})
	}
	id, err := parseIdentity(arn)
	if err != nil {
		return append(out, cli.Check{Name: signIn, Detail: err.Error(),
			Fix: "set source_profile to your SSO or IAM user profile, or run " + rerun + " --source-profile <profile> --yes"})
	}
	email := id.email
	if id.iamUser != "" {
		out = append(out, cli.Check{Name: "sign-in", OK: true, Detail: "IAM user " + id.iamUser + " (profile " + src + ")"})
		if !config.IsEmail(session) {
			return append(out, cli.Check{Name: "session name",
				Detail: fmt.Sprintf("role_session_name is %s, but it must be your email", session), Fix: rerun + " --yes"})
		}
		email = session
	} else {
		out = append(out, cli.Check{Name: "SSO sign-in", OK: true, Detail: email + " (profile " + src + ")"})
	}

	if session != email {
		return append(out, cli.Check{Name: "session name",
			Detail: fmt.Sprintf("role_session_name is %s, but it must be exactly your SSO email %s", session, email),
			Fix:    rerun + " --yes"})
	}
	if err := a.AWS.AssumeRole(ctx, src, roleArn, session); err != nil {
		c := cli.Check{Name: "permission-set access", Detail: fmt.Sprintf("cannot use %s: %v", roleArn, short(err))}
		if awsx.IsAccessDenied(err) && id.iamUser != "" {
			c.Fix = "ask your admin to onboard " + email + " with iam_user: " + id.iamUser + " (and check role_arn, if they gave you one)"
		} else if awsx.IsAccessDenied(err) {
			c.Fix = "ask your admin to onboard " + email + " (and check role_arn, if they gave you one), " +
				"or to let your SSO permission set use the bedrock-users roles"
		}
		return append(out, c)
	}
	out = append(out, cli.Check{Name: "permission-set access", OK: true, Detail: "may use " + roleArn})

	arn, err = a.AWS.Identity(ctx, profile)
	if err != nil {
		c := cli.Check{Name: "personal role", Detail: short(err).Error(), Fix: rerun + " --yes"}
		// Your sign-in worked above, so a rejected token here comes from the profile's region:
		// an opt-in region the account hasn't enabled.
		if awsx.ErrorCode(err) == "InvalidClientTokenId" {
			c.Detail = fmt.Sprintf("region %s rejects your credentials: it's an opt-in region this account hasn't enabled", region)
			c.Fix = "run " + rerun + " --region us-east-1 --yes (or another region), " +
				"or ask your admin to enable " + region
		}
		return append(out, c)
	}
	out = append(out, cli.Check{Name: "personal role", OK: true, Detail: arn})

	if len(models) == 0 {
		models = a.roleModels(ctx, profile, region)
	}
	var p *pauseInfo
	for _, m := range models {
		c := cli.Check{Name: "model " + m, OK: true, Detail: "test call works"}
		if err := a.AWS.Invoke(ctx, profile, region, m); err != nil {
			if p == nil && awsx.IsAccessDenied(err) {
				pi := a.pauseInfo(ctx, profile)
				p = &pi
			}
			c.OK, c.Detail = false, short(err).Error()
			if awsx.IsAccessDenied(err) && awsx.ErrorMessage(err) == "" {
				c.Detail = awsx.ErrorCode(err) + " (AWS gave no reason)"
			}
			c.Fix = modelFix(err, region, m, deref(p))
		}
		out = append(out, c)
	}
	return append(out, a.webSearchChecks(ctx, profile, region)...)
}

// roleModels is every model the personal role allows that the region can call (as bedrock models
// lists them): the models the admin listed and the region's baseline models, or only the baseline
// models when the admin allows any Claude model or the role can't read its policy.
func (a *App) roleModels(ctx context.Context, profile, region string) []string {
	var listed []string
	if _, _, role, err := profileRole(profile); err == nil {
		if doc, err := a.AWS.RolePolicy(ctx, profile, role); err == nil {
			listed, _ = policy.ListedModels(doc)
		}
	}
	return config.RegionModels(region, listed)
}

// webSearchChecks checks the web search gateway, when the admin enabled it: uvx for the MCP proxy
// and a free tools/list call through the personal role.
func (a *App) webSearchChecks(ctx context.Context, profile, region string) []cli.Check {
	url, err := a.AWS.WebSearchURL(ctx, profile, region)
	if err != nil {
		return []cli.Check{{Name: "web search", Detail: short(err).Error()}}
	}
	if url == "" {
		return nil
	}
	var out []cli.Check
	if p, err := exec.LookPath("uvx"); err != nil {
		out = append(out, cli.Check{Name: "uvx", OK: true, Warn: true, Detail: "not on your PATH; Claude Code starts the web search MCP server with it",
			Fix: "install uv: https://docs.astral.sh/uv/getting-started/installation/"})
	} else {
		out = append(out, cli.Check{Name: "uvx", OK: true, Detail: p + " (Claude Code starts the web search MCP server with it)"})
	}
	c := cli.Check{Name: "web search", OK: true, Detail: "gateway answers " + url}
	if err := a.AWS.WebSearch(ctx, profile, websearch.URLRegion(url, region), url, false); err != nil {
		c.OK, c.Detail, c.Fix = false, short(err).Error(), webSearchFix(err)
	}
	return append(out, c)
}

// clockSlack is how far off a clock may be before AWS rejects a signed request.
const clockSlack = 5 * time.Minute

func webSearchFix(err error) string {
	if bad, skew := websearch.BadSignature(err); bad {
		if skew > clockSlack || skew < -clockSlack {
			return fmt.Sprintf("your computer's clock is about %d minutes off, so AWS rejects the signed request: turn on automatic time "+
				"(Linux: sudo timedatectl set-ntp true) and run bedrock doctor again", int(skew.Abs().Round(time.Minute)/time.Minute))
		}
		return "the gateway rejected the request's signature: check your computer's clock, run bedrock doctor again, " +
			"and if it still fails ask your admin"
	}
	if websearch.Denied(err) {
		return "your access is paused (monthly budget used up, or paused by your admin), or your role predates web search: ask your admin"
	}
	return "ask your admin to run bedrock-admin doctor"
}

// pauseInfo is what doctor found out about the pause: unknown when the budget couldn't be read,
// else whether the role is paused and, if so, how the user gets access back.
type pauseInfo struct {
	known, paused bool
	detail        string
}

// pauseInfo reads the role's pause state from its budget, as bedrock usage does.
func (a *App) pauseInfo(ctx context.Context, profile string) pauseInfo {
	account, role, budget, err := ownBudget(profile)
	if err != nil {
		return pauseInfo{}
	}
	b, err := a.AWS.Budget(ctx, profile, account, role, budget)
	if err != nil {
		return pauseInfo{}
	}
	switch b.Pause.State {
	case pause.Paused, pause.PausedByHand:
		_, d := userState(b.Pause, a.now().UTC())
		return pauseInfo{known: true, paused: true, detail: d}
	case pause.Armed, pause.NoAction, pause.Off:
		return pauseInfo{known: true}
	}
	return pauseInfo{}
}

// modelFix explains a failed test call. A denied call's message tells why: an explicit deny in an
// identity-based policy is usually the pause, no allowing policy means the admin doesn't allow the
// model, and an organization policy blocks it for everyone. Bedrock often sends no message; then
// the pause state read from the budget, and the model, decide.
func modelFix(err error, region, model string, p pauseInfo) string {
	if !awsx.IsAccessDenied(err) {
		if awsx.ErrorCode(err) == "ValidationException" || awsx.IsNotFound(err) {
			return "this model is not offered in " + region + ": use another model, or ask your admin for the right region"
		}
		return ""
	}
	msg := awsx.ErrorMessage(err)
	switch {
	case strings.Contains(msg, "service control policy") || strings.Contains(msg, "resource control policy"):
		return "your organization blocks this call: ask your admin"
	case !policy.AllowedModel(model):
		return "your role may only call " + policy.AllowedModelsText() + ": ask your admin if you need this one"
	case p.paused:
		return p.detail
	case strings.Contains(msg, "no identity-based policy allows"):
		return "your admin doesn't allow this model: ask them which models you may use" + regionHint(region)
	case strings.Contains(msg, "explicit deny in an identity-based policy") && p.known:
		return "you are not paused, but a policy denies this call: send your admin this message"
	case strings.Contains(msg, "explicit deny in an identity-based policy"):
		return paused
	case p.known:
		return "you are not paused: your admin doesn't allow this model, or a policy denies it: ask your admin" + regionHint(region)
	}
	return "your Bedrock access is paused (monthly budget used up, or paused by your admin), or your admin " +
		"doesn't allow this model: ask your admin" + regionHint(region)
}

const paused = "your Bedrock access is paused (monthly budget used up, or paused by your admin): ask your admin, or wait for the 1st"

// regionHint points out a region outside the US and EU, which has no built-in models: its global.
// models are allowed only when the admin lists them.
func regionHint(region string) string {
	if config.Supported(region) {
		return ""
	}
	return ". Your profile's region " + region + " is outside the US and EU; use a US or EU region: " +
		"bedrock setup --region us-east-1 --yes"
}

func short(err error) error {
	msg := err.Error()
	if i := strings.LastIndex(msg, "api error "); i >= 0 {
		return fmt.Errorf("%s", msg[i+len("api error "):])
	}
	// Without an error message the SDK prints "https response error StatusCode: 403, RequestID: <id>, <Code>: ".
	if i := strings.LastIndex(msg, "RequestID: "); i >= 0 {
		if j := strings.Index(msg[i:], ", "); j >= 0 {
			return fmt.Errorf("%s", strings.TrimRight(msg[i+j+2:], ": "))
		}
	}
	return err
}

type sdkAWS struct{}

func load(ctx context.Context, profile, region string) (aws.Config, error) {
	cfg, err := awsx.Load(ctx, profile, region)
	if err == nil && cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	return cfg, err
}

func (sdkAWS) Identity(ctx context.Context, profile string) (string, error) {
	cfg, err := load(ctx, profile, "")
	if err != nil {
		return "", err
	}
	r, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}
	return aws.ToString(r.Arn), nil
}

func (sdkAWS) UserEmail(ctx context.Context, profile, user string) (string, error) {
	cfg, err := load(ctx, profile, "")
	if err != nil {
		return "", err
	}
	r, err := iam.NewFromConfig(cfg).ListUserTags(ctx, &iam.ListUserTagsInput{UserName: aws.String(user)})
	if err != nil {
		return "", err
	}
	for _, t := range r.Tags {
		if aws.ToString(t.Key) == policy.OwnerTag {
			return aws.ToString(t.Value), nil
		}
	}
	return "", nil
}

func (sdkAWS) AssumeRole(ctx context.Context, profile, roleArn, session string) error {
	cfg, err := load(ctx, profile, "")
	if err != nil {
		return err
	}
	_, err = sts.NewFromConfig(cfg).AssumeRole(ctx, &sts.AssumeRoleInput{RoleArn: aws.String(roleArn),
		RoleSessionName: aws.String(session), DurationSeconds: aws.Int32(900)})
	return err
}

func (sdkAWS) Invoke(ctx context.Context, profile, region, model string) error {
	cfg, err := load(ctx, profile, region)
	if err != nil {
		return err
	}
	_, err = bedrockruntime.NewFromConfig(cfg).Converse(ctx, &bedrockruntime.ConverseInput{ModelId: aws.String(model),
		Messages: []rtypes.Message{{Role: rtypes.ConversationRoleUser,
			Content: []rtypes.ContentBlock{&rtypes.ContentBlockMemberText{Value: "Reply with OK."}}}},
		InferenceConfig: &rtypes.InferenceConfiguration{MaxTokens: aws.Int32(policy.TestCallTokens(model))}})
	return err
}

// WebSearchURL looks for the gateway in the profile's region, then in each region that has web
// search: the admin's setup region can differ from the user's. The URL names the gateway's region.
func (sdkAWS) WebSearchURL(ctx context.Context, profile, region string) (string, error) {
	_, id, _, err := profileRole(profile)
	if err != nil {
		return "", err
	}
	regions := []string{region}
	for _, r := range config.WebSearchRegions {
		if !slices.Contains(regions, r) {
			regions = append(regions, r)
		}
	}
	var firstErr error
	answered := false
	for _, r := range regions {
		cfg, err := load(ctx, profile, r)
		if err != nil {
			return "", err
		}
		g, err := websearch.FindGateway(ctx, bedrockagentcorecontrol.NewFromConfig(cfg), policy.WebSearchGateway(id))
		switch {
		case err != nil && awsx.IsAccessDenied(err):
			return "", nil // the role has no web search statement: the admin hasn't enabled it
		case err != nil:
			// AgentCore may not be offered in this region: keep looking.
			firstErr = cmp.Or(firstErr, err)
		case g != nil:
			return g.URL, nil
		default:
			answered = true
		}
	}
	if answered {
		return "", nil
	}
	return "", firstErr
}

func (sdkAWS) WebSearch(ctx context.Context, profile, region, url string, search bool) error {
	cfg, err := load(ctx, profile, region)
	if err != nil {
		return err
	}
	if search {
		_, err = websearch.Search(ctx, cfg, url, "Amazon Bedrock")
		return err
	}
	res, err := websearch.MCP(ctx, cfg, url, "tools/list", map[string]any{})
	if err != nil {
		return err
	}
	if ok, err := websearch.HasTool(res); err != nil || !ok {
		return fmt.Errorf("the gateway doesn't offer %s", websearch.ToolName)
	}
	return nil
}

func deref(p *pauseInfo) pauseInfo {
	if p == nil {
		return pauseInfo{}
	}
	return *p
}
