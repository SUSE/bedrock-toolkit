package usercli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/pause"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
	"github.com/SUSE/bedrock-toolkit/internal/websearch"
)

const email = "achen@example.com"

type fakeAWS struct {
	identity   map[string]string // profile -> ARN
	idErr      map[string]error  // profile -> Identity error
	assumeErr  error
	invokeErrs map[string]error
	invoked    []string
	searchURL  string
	searchErr  error
	searches   []bool
	searchIn   []string
	budget     Budget
	budgetErr  error
	budgetArgs string
	rolePolicy string
	policyErr  error
	policyRole string
	userEmail  map[string]string // IAM user -> email tag
	files      map[string]*usage.UserFile
	filesErr   error
	filesAsked []string
}

func (f *fakeAWS) UsageFiles(_ context.Context, _, role string, months []string) (map[string]*usage.UserFile, error) {
	f.filesAsked = append(f.filesAsked, role+" "+strings.Join(months, ","))
	out := map[string]*usage.UserFile{}
	for _, m := range months {
		if x := f.files[m]; x != nil {
			out[m] = x
		}
	}
	return out, f.filesErr
}

func (f *fakeAWS) UserEmail(_ context.Context, _, user string) (string, error) {
	if e, ok := f.userEmail[user]; ok {
		return e, nil
	}
	return "", &smithy.GenericAPIError{Code: "AccessDenied", Message: "not authorized to perform: iam:ListUserTags"}
}

func (f *fakeAWS) RolePolicy(_ context.Context, _, role string) (string, error) {
	f.policyRole = role
	return f.rolePolicy, f.policyErr
}

func (f *fakeAWS) Budget(_ context.Context, profile, account, role, budget string) (Budget, error) {
	f.budgetArgs = strings.Join([]string{profile, account, role, budget}, " ")
	return f.budget, f.budgetErr
}

func (f *fakeAWS) Identity(_ context.Context, profile string) (string, error) {
	if err, ok := f.idErr[profile]; ok {
		return "", err
	}
	if a, ok := f.identity[profile]; ok {
		return a, nil
	}
	return "", errors.New("the SSO session has expired or is invalid")
}

func (f *fakeAWS) AssumeRole(context.Context, string, string, string) error { return f.assumeErr }

func (f *fakeAWS) Invoke(_ context.Context, _, region, model string) error {
	f.invoked = append(f.invoked, region+" "+model)
	return f.invokeErrs[model]
}

func (f *fakeAWS) WebSearchURL(context.Context, string, string) (string, error) {
	return f.searchURL, nil
}

func (f *fakeAWS) WebSearch(_ context.Context, _, region, _ string, search bool) error {
	f.searches = append(f.searches, search)
	f.searchIn = append(f.searchIn, region)
	return f.searchErr
}

func newFake() *fakeAWS {
	return &fakeAWS{identity: map[string]string{
		"sso":     "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_Dev_abc123/" + email,
		"bedrock": "arn:aws:sts::111122223333:assumed-role/bedrock-user-bedrock-achen/" + email,
	}}
}

const ssoConfig = "[profile sso]\nsso_session = corp\nregion = us-west-2\n\n[sso-session corp]\nsso_start_url = https://x\n"

func run(t *testing.T, aws *fakeAWS, config, stdin string, args ...string) (code int, out, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "config")
	if config != "" {
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AWS_CONFIG_FILE", path)
	var o, e bytes.Buffer
	a := &App{Version: "test", In: strings.NewReader(stdin), Out: &o, Err: &e, AWS: aws,
		Terminal: func() bool { return stdin != "" }}
	code = a.Main(context.Background(), args)
	return code, o.String() + e.String(), path
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const wantBlock = "[profile bedrock]\nrole_arn = arn:aws:iam::111122223333:role/bedrock-users/bedrock/bedrock-user-bedrock-achen\n" +
	"source_profile = sso\nrole_session_name = achen@example.com\nregion = us-west-2\n"

func TestSetupWritesProfile(t *testing.T) {
	f := newFake()
	code, out, path := run(t, f, ssoConfig, "", "setup", "--id", "bedrock")
	if code != cli.OK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if got := read(t, path); got != ssoConfig+"\n"+wantBlock {
		t.Fatalf("config:\n%s", got)
	}
	if read(t, path+".bak") != ssoConfig {
		t.Fatal("no backup")
	}
	for _, want := range []string{"ok    profile", "ok    SSO sign-in: achen@example.com", "ok    permission-set access",
		"ok    model us.anthropic.claude-haiku-5-5", "All checks passed."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// doctor tests every model the role allows in the region: the US baseline, Claude, OpenAI and the others.
	if len(f.invoked) != 13 || !strings.HasPrefix(f.invoked[0], "us-west-2 us.anthropic.") || f.invoked[12] != "us-west-2 us.zai.glm-5.4" {
		t.Fatalf("invoked %v", f.invoked)
	}

	// Again: nothing to change.
	if code, out, _ := run(t, newFake(), ssoConfig, "", "setup"); code == cli.OK || !strings.Contains(out, "no --id") {
		t.Fatalf("without --id: %d\n%s", code, out)
	}
	code, out, _ = run(t, f, read(t, path), "", "setup", "--id", "bedrock")
	if code != cli.OK || !strings.Contains(out, "already set up") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	// Again without --id: the profile's role gives it.
	code, out, _ = run(t, f, read(t, path), "", "setup")
	if code != cli.OK || !strings.Contains(out, "Using --id bedrock from profile bedrock") || !strings.Contains(out, "already set up") {
		t.Fatalf("reusing the id: exit %d\n%s", code, out)
	}
}

func TestSetupReusesRoleArn(t *testing.T) {
	custom := "arn:aws:iam::111122223333:role/bedrock-users/bedrock/achen-custom"
	old := ssoConfig + "\n[profile bedrock]\nrole_arn = " + custom + "\nsource_profile = sso\n"
	code, out, path := run(t, newFake(), old, "", "setup", "--yes")
	if code != cli.OK || !strings.Contains(out, "Using its role_arn") || !strings.Contains(read(t, path), "role_arn = "+custom+"\n") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestSetupWrongID(t *testing.T) {
	f := newFake()
	f.assumeErr = &smithy.GenericAPIError{Code: "AccessDenied", Message: "not authorized"}
	old := ssoConfig + "\n" + wantBlock
	code, out, path := run(t, f, old, "", "setup", "--id", "bedrok", "--yes")
	if code != cli.Error || read(t, path) != old {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{"bedrock-user-bedrok-achen", "profile is unchanged", "Check --id bedrok", "onboard achen@example.com"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	f.assumeErr = errors.New("connection refused")
	if code, out, _ = run(t, f, ssoConfig, "", "setup", "--id", "bedrock"); code != cli.Error || !strings.Contains(out, "connection refused") {
		t.Fatalf("other error: exit %d\n%s", code, out)
	}
}

func TestSetupArgs(t *testing.T) {
	for arn, want := range map[string]string{
		"arn:aws:iam::111122223333:role/bedrock-users/rancher/bedrock-user-rancher-achen": "bedrock setup --id rancher",
		"arn:aws:iam::111122223333:role/bedrock-users/rancher/achen":                      "bedrock setup --role-arn arn:aws:iam::111122223333:role/bedrock-users/rancher/achen",
		"arn:aws:iam::111122223333:role/other":                                            "bedrock setup --role-arn arn:aws:iam::111122223333:role/other",
	} {
		if got := setupArgs(arn, DefaultProfile); got != want {
			t.Errorf("%s: %q, want %q", arn, got, want)
		}
	}
	if got := setupArgs("arn:aws:iam::1:role/bedrock-users/x/bedrock-user-x-a", "br"); got != "bedrock setup --id x --profile-name br" {
		t.Errorf("profile name: %q", got)
	}
}

func TestSetupFlags(t *testing.T) {
	f := newFake()
	f.identity["br"] = f.identity["bedrock"]
	code, out, path := run(t, f, ssoConfig, "", "setup", "--region", "eu-central-1",
		"--role-arn", "arn:aws:iam::111122223333:role/bedrock-users/bedrock/bedrock-user-bedrock-alex", "--profile-name", "br")
	if code != cli.OK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	got := read(t, path)
	for _, want := range []string{"[profile br]\n", "role_arn = arn:aws:iam::111122223333:role/bedrock-users/bedrock/bedrock-user-bedrock-alex\n",
		"region = eu-central-1\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("config lacks %q:\n%s", want, got)
		}
	}
}

func TestSetupAsksBeforeReplacing(t *testing.T) {
	old := ssoConfig + "\n[profile bedrock]\nrole_arn = x\n"
	code, out, path := run(t, newFake(), old, "", "setup", "--id", "bedrock")
	if code != cli.Error || !strings.Contains(out, "--yes") || read(t, path) != old {
		t.Fatalf("no terminal: exit %d\n%s", code, out)
	}
	code, _, path = run(t, newFake(), old, "n\n", "setup", "--id", "bedrock")
	if code != cli.Error || read(t, path) != old {
		t.Fatalf("answered no: exit %d", code)
	}
	code, out, path = run(t, newFake(), old, "y\n", "setup", "--id", "bedrock")
	if code != cli.OK || !strings.HasSuffix(read(t, path), wantBlock) || read(t, path+".bak") != old {
		t.Fatalf("answered yes: exit %d\n%s", code, out)
	}
	code, _, path = run(t, newFake(), old, "", "setup", "--id", "bedrock", "--yes")
	if code != cli.OK || !strings.HasSuffix(read(t, path), wantBlock) {
		t.Fatalf("--yes: exit %d", code)
	}
}

func TestSetupChoosesSignInProfile(t *testing.T) {
	two := ssoConfig + "\n[profile sso2]\nsso_start_url = https://y\n"
	code, out, _ := run(t, newFake(), two, "", "setup", "--id", "bedrock")
	if code != cli.Error || !strings.Contains(out, "--source-profile") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out, path := run(t, newFake(), two, "nope\nsso\n", "setup", "--id", "bedrock")
	if code != cli.OK || !strings.Contains(read(t, path), "source_profile = sso\n") || !strings.Contains(out, "Enter a number from 1 to 2") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out, path = run(t, newFake(), two, "1\n", "setup", "--id", "bedrock")
	if code != cli.OK || !strings.Contains(read(t, path), "source_profile = sso\n") {
		t.Fatalf("by number: exit %d\n%s", code, out)
	}
	code, out, _ = run(t, newFake(), "[default]\nregion = us-west-2\n", "", "setup", "--id", "bedrock")
	if code != cli.Error || !strings.Contains(out, "no SSO profile") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out, _ = run(t, newFake(), "[profile sso]\nsso_session = corp\n", "", "setup", "--id", "bedrock")
	if code != cli.Error || !strings.Contains(out, "--region") {
		t.Fatalf("no region: exit %d\n%s", code, out)
	}
}

func TestSetupNotSignedIn(t *testing.T) {
	f := newFake()
	delete(f.identity, "sso")
	code, out, _ := run(t, f, ssoConfig, "", "setup", "--id", "bedrock")
	if code != cli.Error || !strings.Contains(out, "bedrock login --profile sso") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	f = newFake()
	f.identity["sso"] = "arn:aws:iam::111122223333:root"
	if code, out, _ = run(t, f, ssoConfig, "", "setup", "--id", "bedrock"); code != cli.Error || !strings.Contains(out, "use your IAM user's access key") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestDoctorFailures(t *testing.T) {
	setUp := ssoConfig + "\n" + wantBlock
	cases := []struct {
		name, config string
		change       func(*fakeAWS)
		want         []string
	}{
		{"no profile", ssoConfig, nil, []string{"FAIL  profile: no profile bedrock", "fix: run the bedrock setup command your admin sent"}},
		{"inline comment", strings.Replace(setUp, "achen@example.com\n", "achen@example.com # me\n", 1), nil,
			[]string{"comment at the end of the line"}},
		{"signed out", setUp, func(f *fakeAWS) { delete(f.identity, "sso") }, []string{"FAIL  SSO sign-in", "fix: bedrock login --profile sso"}},
		{"session name", strings.Replace(setUp, "role_session_name = achen@example.com", "role_session_name = alex.chen@example.com", 1),
			nil, []string{"must be exactly your SSO email achen@example.com", "fix: bedrock setup --id bedrock --yes"}},
		{"not onboarded", setUp, func(f *fakeAWS) {
			f.assumeErr = &smithy.GenericAPIError{Code: "AccessDenied", Message: "not authorized"}
		},
			[]string{"FAIL  permission-set access", "ask your admin to onboard achen@example.com"}},
		{"opt-in region", setUp, func(f *fakeAWS) {
			f.idErr = map[string]error{"bedrock": &smithy.GenericAPIError{Code: "InvalidClientTokenId", Message: "The security token included in the request is invalid"}}
		}, []string{"FAIL  personal role: region us-west-2 rejects your credentials", "ask your admin to enable us-west-2"}},
		{"paused", setUp, func(f *fakeAWS) {
			f.invokeErrs = map[string]error{"us.anthropic.claude-haiku-5-5": &smithy.GenericAPIError{
				Code: "AccessDeniedException", Message: "... with an explicit deny in an identity-based policy"}}
		}, []string{"FAIL  model us.anthropic.claude-haiku-5-5", "paused"}},
		{"denied, budget says paused", setUp, func(f *fakeAWS) {
			f.invokeErrs = map[string]error{"us.anthropic.claude-haiku-5-5": &smithy.GenericAPIError{Code: "AccessDeniedException"}}
			f.budget = Budget{Pause: pause.Status{State: pause.PausedByHand, By: "admin@example.com"}}
		}, []string{"AccessDeniedException (AWS gave no reason)", "fix: PAUSED by your admin (admin@example.com)"}},
		{"denied, budget says not paused", setUp, func(f *fakeAWS) {
			f.invokeErrs = map[string]error{"us.anthropic.claude-haiku-5-5": &smithy.GenericAPIError{Code: "AccessDeniedException"}}
			f.budget = Budget{Pause: pause.Status{State: pause.Armed}}
		}, []string{"AccessDeniedException (AWS gave no reason)", "fix: you are not paused"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			if c.change != nil {
				c.change(f)
			}
			code, out, _ := run(t, f, c.config, "", "doctor")
			if code != cli.Problem {
				t.Fatalf("exit %d\n%s", code, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

func TestDoctorJSONAndModels(t *testing.T) {
	f := newFake()
	code, out, _ := run(t, f, ssoConfig+"\n"+wantBlock, "", "doctor", "--json", "--model", "us.anthropic.claude-opus-4-1")
	if code != cli.OK || !strings.Contains(out, `"ok": true`) || len(f.invoked) != 1 || !strings.HasSuffix(f.invoked[0], "opus-4-1") {
		t.Fatalf("exit %d %v\n%s", code, f.invoked, out)
	}
}

func runClaudeCmd(t *testing.T, cfg string, runner ClaudeRunner, args ...string) (int, string) {
	t.Helper()
	return runClaudeWith(t, newFake(), cfg, runner, args...)
}

func runClaudeWith(t *testing.T, f *fakeAWS, cfg string, runner ClaudeRunner, args ...string) (int, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", path)
	var o bytes.Buffer
	a := &App{Version: "test", In: strings.NewReader(""), Out: &o, Err: &o, AWS: f, Claude: runner}
	return a.Main(context.Background(), append([]string{"claude"}, args...)), o.String()
}

func TestClaude(t *testing.T) {
	cfg := ssoConfig + "\n" + strings.ReplaceAll(wantBlock, "us-west-2", "eu-central-1")
	t.Setenv("ANTHROPIC_API_KEY", "sk-personal")
	t.Setenv("CLAUDE_CONFIG_DIR", "/home/me/.claude-personal")
	var gotDir string
	var gotEnv, gotArgs []string
	ok := func(_ context.Context, dir string, env, args []string) (string, error) {
		gotDir, gotEnv, gotArgs = dir, env, args
		if _, err := os.Stat(dir); err != nil {
			t.Error("the temporary folder doesn't exist during the run")
		}
		return "OK\n", nil
	}
	code, out := runClaudeCmd(t, cfg, ok)
	for _, want := range []string{"ok    Claude Code with eu.anthropic.claude-sonnet-5-5: answered OK",
		`"CLAUDE_CODE_USE_BEDROCK": "1"`, `"AWS_PROFILE": "bedrock"`, `"AWS_REGION": "eu-central-1"`,
		`"ANTHROPIC_DEFAULT_HAIKU_MODEL": "eu.anthropic.claude-haiku-5-5"`, `"awsAuthRefresh": "bedrock login --profile sso"`,
		"CLAUDE_CONFIG_DIR=~/.claude-work claude", "/setup-bedrock",
		"AWS region:        eu-central-1", "AWS profile name:  bedrock",
		"Model list:        eu.anthropic.claude-sonnet-5-5  (the first is the default)\n                     eu.anthropic.claude-opus-5-5\n                     eu.anthropic.claude-haiku-5-5"} {
		if code != cli.OK || !strings.Contains(out, want) {
			t.Fatalf("exit %d, missing %q in\n%s", code, want, out)
		}
	}
	env := strings.Join(gotEnv, "\n")
	if strings.Contains(env, "sk-personal") || strings.Contains(env, ".claude-personal") ||
		!strings.Contains(env, "CLAUDE_CONFIG_DIR="+gotDir) || !strings.Contains(env, "AWS_PROFILE=bedrock") {
		t.Errorf("env:\n%s", env)
	}
	if args := strings.Join(gotArgs, " "); !strings.Contains(args, "-p Reply with OK. --model eu.anthropic.claude-sonnet-5-5 --tools  --strict-mcp-config --bare") {
		t.Errorf("args: %s", args)
	}
	if _, err := os.Stat(gotDir); !os.IsNotExist(err) {
		t.Error("the temporary folder was not removed")
	}

	denied := func(context.Context, string, []string, []string) (string, error) {
		return "API Error: AccessDeniedException: explicit deny", errors.New("exit status 1")
	}
	if code, out := runClaudeCmd(t, cfg, denied); code != cli.Problem || !strings.Contains(out, "FAIL  Claude Code") ||
		!strings.Contains(out, "fix: run bedrock doctor") || !strings.Contains(out, `"AWS_PROFILE"`) {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	missing := func(context.Context, string, []string, []string) (string, error) { return "", exec.ErrNotFound }
	if code, out := runClaudeCmd(t, cfg, missing); code != cli.OK || !strings.Contains(out, "claude is not on your PATH") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	called := false
	never := func(context.Context, string, []string, []string) (string, error) { called = true; return "", nil }
	if code, out := runClaudeCmd(t, cfg, never, "--no-test"); code != cli.OK || called || strings.Contains(out, "Testing") {
		t.Fatalf("exit %d, called %v:\n%s", code, called, out)
	}
	if code, out := runClaudeCmd(t, ssoConfig, never); code != cli.Error || !strings.Contains(out, "run bedrock setup first") {
		t.Fatalf("exit %d: %s", code, out)
	}
	keyCfg := keyConfig + "\n" + strings.Replace(wantBlock, "source_profile = sso", "source_profile = keys", 1)
	if code, out := runClaudeCmd(t, keyCfg, never, "--no-test"); code != cli.OK || strings.Contains(out, "awsAuthRefresh") ||
		!strings.Contains(out, `"AWS_PROFILE": "bedrock"`) {
		t.Fatalf("access key profile: exit %d:\n%s", code, out)
	}
	// An access key profile only in ~/.aws/credentials isn't in the config file at all.
	credsOnly := strings.Replace(wantBlock, "source_profile = sso", "source_profile = creds-only", 1)
	if code, out := runClaudeCmd(t, credsOnly, never, "--no-test"); code != cli.OK || strings.Contains(out, "awsAuthRefresh") {
		t.Fatalf("credentials-only profile: exit %d:\n%s", code, out)
	}
}

const gatewayURL = "https://bedrock-web-search-abc.gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp"

func TestClaudeWebSearch(t *testing.T) {
	cfg := ssoConfig + "\n" + strings.ReplaceAll(wantBlock, "us-west-2", "us-east-1")
	t.Setenv("PATH", t.TempDir())
	ok := func(context.Context, string, []string, []string) (string, error) { return "OK\n", nil }

	f := newFake()
	if code, out := runClaudeWith(t, f, cfg, ok); code != cli.OK || strings.Contains(out, "Web search") || len(f.searches) != 0 {
		t.Fatalf("disabled: exit %d %v\n%s", code, f.searches, out)
	}

	f = newFake()
	f.searchURL = gatewayURL
	code, out := runClaudeWith(t, f, cfg, ok)
	for _, want := range []string{"ok    web search: answered",
		`claude mcp add-json web-search '{"args":["mcp-proxy-for-aws@1.7.0","` + gatewayURL +
			`","--service","bedrock-agentcore","--profile","bedrock","--region","us-east-1"],"command":"uvx"}' --scope user`,
		"use the web-search MCP tool", "uvx is not on your PATH", "Managed MCP", "local (stdio)", "\n      --service\n      bedrock-agentcore"} {
		if code != cli.OK || !strings.Contains(out, want) {
			t.Fatalf("exit %d, missing %q in\n%s", code, want, out)
		}
	}
	if len(f.searches) != 1 || !f.searches[0] {
		t.Errorf("searches = %v", f.searches)
	}

	f = newFake()
	f.searchURL = gatewayURL
	if code, out := runClaudeWith(t, f, cfg, ok, "--no-search-test"); code != cli.OK || len(f.searches) != 0 || !strings.Contains(out, "add-json web-search") {
		t.Fatalf("--no-search-test: exit %d %v\n%s", code, f.searches, out)
	}

	// A user in another region still gets the setup region's gateway, called in its own region.
	f = newFake()
	f.searchURL = gatewayURL
	euCfg := ssoConfig + "\n" + strings.ReplaceAll(wantBlock, "us-west-2", "eu-central-1")
	code, out = runClaudeWith(t, f, euCfg, ok)
	if code != cli.OK || !strings.Contains(out, `"--region","us-east-1"],"command":"uvx"}`) ||
		!strings.Contains(out, "AWS region:        eu-central-1") || !slices.Equal(f.searchIn, []string{"us-east-1"}) {
		t.Fatalf("other region: exit %d %v\n%s", code, f.searchIn, out)
	}

	f = newFake()
	f.searchURL, f.searchErr = gatewayURL, &websearch.HTTPError{Status: 403, Body: "denied"}
	if code, out := runClaudeWith(t, f, cfg, ok); code != cli.Problem || !strings.Contains(out, "FAIL  web search") || !strings.Contains(out, "paused") {
		t.Fatalf("denied: exit %d\n%s", code, out)
	}

}

func TestDoctorWebSearch(t *testing.T) {
	setUp := ssoConfig + "\n" + wantBlock
	bin := t.TempDir()
	t.Setenv("PATH", bin)

	f := newFake()
	if code, out, _ := run(t, f, setUp, "", "doctor"); code != cli.OK || strings.Contains(out, "web search") {
		t.Fatalf("disabled: exit %d\n%s", code, out)
	}

	f = newFake()
	f.searchURL = gatewayURL
	code, out, _ := run(t, f, setUp, "", "doctor")
	if code != cli.OK || !strings.Contains(out, "WARN  uvx") || !strings.Contains(out, "ok    web search") ||
		len(f.searches) != 1 || f.searches[0] {
		t.Fatalf("no uvx: exit %d %v\n%s", code, f.searches, out)
	}

	if err := os.WriteFile(filepath.Join(bin, "uvx"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f = newFake()
	f.searchURL, f.searchErr = gatewayURL, &websearch.HTTPError{Status: 403, Body: "denied"}
	code, out, _ = run(t, f, setUp, "", "doctor")
	if code != cli.Problem || !strings.Contains(out, "ok    uvx") || !strings.Contains(out, "FAIL  web search") || !strings.Contains(out, "paused") {
		t.Fatalf("denied: exit %d\n%s", code, out)
	}

	for _, tc := range []struct {
		skew time.Duration
		want string
	}{{12 * time.Minute, "clock is about 12 minutes off"}, {time.Minute, "rejected the request's signature"}} {
		f = newFake()
		f.searchURL, f.searchErr = gatewayURL, &websearch.HTTPError{Status: 401, Body: "Invalid credentials", Skew: tc.skew}
		code, out, _ = run(t, f, setUp, "", "doctor")
		if code != cli.Problem || !strings.Contains(out, tc.want) || strings.Contains(out, "paused") {
			t.Fatalf("401 with skew %s: exit %d\n%s", tc.skew, code, out)
		}
	}
}

const keyConfig = "[profile keys]\nregion = us-west-2\n"

func iamFake() *fakeAWS {
	f := newFake()
	f.identity["keys"] = "arn:aws:iam::111122223333:user/devs/achen.dev"
	f.userEmail = map[string]string{"achen.dev": email}
	return f
}

func TestSetupIAMUser(t *testing.T) {
	f := iamFake()
	code, out, path := run(t, f, keyConfig, "", "setup", "--id", "bedrock", "--source-profile", "keys")
	if code != cli.OK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	want := strings.Replace(wantBlock, "source_profile = sso", "source_profile = keys", 1)
	if got := read(t, path); !strings.HasSuffix(got, want) {
		t.Fatalf("config:\n%s", got)
	}
	if !strings.Contains(out, "ok    sign-in: IAM user achen.dev (profile keys)") {
		t.Fatalf("output:\n%s", out)
	}

	// The access key may be only in the credentials file: no section in the config, region from the flag.
	code, out, _ = run(t, iamFake(), "", "", "setup", "--id", "bedrock", "--sso-profile", "keys", "--region", "us-west-2")
	if code != cli.OK {
		t.Fatalf("credentials-only profile: exit %d\n%s", code, out)
	}

	// No region in the key profile: --default-region applies; the profile's own region wins over it.
	code, out, path = run(t, iamFake(), "", "", "setup", "--id", "bedrock", "--source-profile", "keys", "--default-region", "us-east-1")
	if code != cli.OK || !strings.Contains(read(t, path), "region = us-east-1\n") {
		t.Fatalf("--default-region: exit %d\n%s", code, out)
	}
	code, out, path = run(t, iamFake(), keyConfig, "", "setup", "--id", "bedrock", "--source-profile", "keys", "--default-region", "us-east-1")
	if code != cli.OK || !strings.HasSuffix(read(t, path), want) {
		t.Fatalf("profile region over --default-region: exit %d\n%s", code, out)
	}

	// Not onboarded: the tags can't be read; --email works around it.
	f = iamFake()
	f.userEmail = nil
	code, out, _ = run(t, f, keyConfig, "", "setup", "--id", "bedrock", "--source-profile", "keys")
	if code != cli.Error || !strings.Contains(out, "iam_user: achen.dev") {
		t.Fatalf("no tags: exit %d\n%s", code, out)
	}
	code, out, path = run(t, f, keyConfig, "", "setup", "--id", "bedrock", "--source-profile", "keys", "--email", email)
	if code != cli.OK || !strings.HasSuffix(read(t, path), want) {
		t.Fatalf("--email: exit %d\n%s", code, out)
	}

	// Bad key: no SSO login hint.
	f = iamFake()
	delete(f.identity, "keys")
	code, out, _ = run(t, f, keyConfig, "", "setup", "--id", "bedrock", "--source-profile", "keys")
	if code != cli.Error || !strings.Contains(out, "bedrock configure access-key --profile-name keys") {
		t.Fatalf("bad key: exit %d\n%s", code, out)
	}
}

func TestDoctorIAMUser(t *testing.T) {
	setUp := keyConfig + "\n" + strings.Replace(wantBlock, "source_profile = sso", "source_profile = keys", 1)
	f := iamFake()
	f.assumeErr = &smithy.GenericAPIError{Code: "AccessDenied", Message: "not authorized"}
	code, out, _ := run(t, f, setUp, "", "doctor")
	if code != cli.Problem || !strings.Contains(out, "onboard achen@example.com with iam_user: achen.dev") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	f = iamFake()
	delete(f.identity, "keys")
	code, out, _ = run(t, f, setUp, "", "doctor")
	if code != cli.Problem || !strings.Contains(out, "FAIL  sign-in") || !strings.Contains(out, "bedrock configure access-key --profile-name keys") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out, _ = run(t, iamFake(), setUp, "", "doctor")
	if code != cli.OK {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestConfigureAccessKey(t *testing.T) {
	creds := filepath.Join(t.TempDir(), "credentials")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", creds)
	f := iamFake()
	f.identity["bedrock-key"] = f.identity["keys"]
	const id, secret = "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	code, out, _ := run(t, f, "", id+"\n"+secret+"\n", "configure", "access-key")
	if code != cli.OK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if got := read(t, creds); got != "[bedrock-key]\naws_access_key_id = "+id+"\naws_secret_access_key = "+secret+"\n" {
		t.Fatalf("credentials:\n%s", got)
	}
	code, out2, path := run(t, f, "", "", "setup", "--id", "bedrock", "--source-profile", "bedrock-key", "--region", "us-west-2")
	if got := read(t, path); code != cli.OK || !strings.Contains(got, "source_profile = bedrock-key\n") {
		t.Fatalf("setup: exit %d\n%s\n%s", code, out2, got)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("printed the secret:\n%s", out)
	}
	for _, c := range []struct{ stdin, want string }{
		{"AKIA123\n" + secret + "\n", "not an access key ID"},
		{id + "\nshort\n", "not a secret access key"},
	} {
		if code, out, _ := run(t, iamFake(), "", c.stdin, "configure", "access-key"); code == cli.OK || !strings.Contains(out, c.want) {
			t.Fatalf("%q: exit %d\n%s", c.stdin, code, out)
		}
	}
}

func TestWhoami(t *testing.T) {
	t.Setenv("AWS_PROFILE", "")
	code, out, _ := run(t, newFake(), wantBlock, "", "whoami")
	if code != cli.OK || !strings.Contains(out, "Profile:  bedrock\nAccount:  111122223333\nIdentity: role bedrock-user-bedrock-achen, session "+email+"\n") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out, _ = run(t, newFake(), wantBlock, "", "whoami", "--profile", "sso")
	if code != cli.OK || !strings.Contains(out, "Identity: SSO user "+email+", permission set Dev\n") {
		t.Fatalf("--profile sso: exit %d\n%s", code, out)
	}
	// When no [profile bedrock] or [default] exists, interactive whoami prompts to select.
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	code, out, _ = run(t, newFake(), ssoConfig, "1\n", "whoami")
	if code != cli.OK || !strings.Contains(out, "Profile:  sso\n") {
		t.Fatalf("interactive whoami: exit %d\n%s", code, out)
	}
}

func TestDoctorSelectsCustomBedrockProfile(t *testing.T) {
	custom := ssoConfig + "\n" + strings.Replace(wantBlock, "[profile bedrock]", "[profile bedrock-qa]", 1)
	f := newFake()
	f.identity["bedrock-qa"] = f.identity["bedrock"]
	code, out, _ := run(t, f, custom, "1\n", "doctor")
	if code != cli.OK || !strings.Contains(out, "bedrock-qa") {
		t.Fatalf("interactive doctor: exit %d\n%s", code, out)
	}
	// Non-interactive lists the configured Bedrock profile and asks for --profile-name.
	code, out, _ = run(t, f, custom, "", "doctor")
	if code != cli.Error || !strings.Contains(out, "--profile-name") || !strings.Contains(out, "bedrock-qa") {
		t.Fatalf("non-interactive doctor: exit %d\n%s", code, out)
	}
}

func TestOutsideUSAndEU(t *testing.T) {
	code, out, path := run(t, newFake(), ssoConfig, "", "setup", "--id", "bedrock", "--region", "ap-northeast-1")
	if code != cli.OK || !strings.Contains(out, "no built-in models") || !strings.Contains(read(t, path), "region = ap-northeast-1") {
		t.Fatalf("setup outside the US and EU: exit %d\n%s", code, out)
	}
	never := func(context.Context, string, []string, []string) (string, error) {
		t.Fatal("Claude Code ran")
		return "", nil
	}
	cfg := ssoConfig + "\n" + strings.ReplaceAll(wantBlock, "us-west-2", "ap-northeast-1")
	if code, out := runClaudeCmd(t, cfg, never); code == cli.OK || !strings.Contains(out, "no built-in models") {
		t.Fatalf("claude outside the US and EU without listed models: exit %d\n%s", code, out)
	}
	f := newFake()
	f.rolePolicy = policy.UserInvoke("111122223333", "bedrock", "r", "b", "", "", []string{"global.anthropic.claude-sonnet-5-5"})
	if code, out := runClaudeWith(t, f, cfg, never, "--no-test"); code != cli.OK ||
		!strings.Contains(out, `"ANTHROPIC_MODEL": "global.anthropic.claude-sonnet-5-5"`) ||
		strings.Contains(out, `"ANTHROPIC_DEFAULT_OPUS_MODEL"`) {
		t.Fatalf("claude outside the US and EU with listed global model: exit %d\n%s", code, out)
	}
	if code, out := runClaudeCmd(t, cfg, never, "--no-test", "--model", "global.anthropic.claude-opus-5-5"); code != cli.OK ||
		!strings.Contains(out, `"ANTHROPIC_MODEL": "global.anthropic.claude-opus-5-5"`) {
		t.Fatalf("claude outside the US and EU with --model: exit %d\n%s", code, out)
	}
}

func TestClaudeOnlyClaudeModels(t *testing.T) {
	never := func(context.Context, string, []string, []string) (string, error) {
		t.Fatal("Claude Code ran")
		return "", nil
	}
	code, out := runClaudeCmd(t, ssoConfig+"\n"+wantBlock, never, "--model", "us.xai.grok-4.7")
	if code == cli.OK || !strings.Contains(out, "Claude models only") || !strings.Contains(out, "bedrock doctor --model us.xai.grok-4.7") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestDoctorListedModels(t *testing.T) {
	f := newFake()
	f.rolePolicy = policy.UserInvoke("111122223333", "bedrock", "r", "b", "", "", []string{"eu.anthropic.claude-opus-4-8", "us.anthropic.claude-opus-4-8"})
	run(t, f, ssoConfig+"\n"+wantBlock, "", "doctor")
	// The listed model the region can call, then the region's baseline; not the eu. one.
	if len(f.invoked) != 14 || f.invoked[0] != "us-west-2 us.anthropic.claude-opus-4-8" || slices.Contains(f.invoked, "us-west-2 eu.anthropic.claude-opus-4-8") {
		t.Fatalf("invoked %v", f.invoked)
	}
}
