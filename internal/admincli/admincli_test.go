package admincli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	btypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"

	"github.com/SUSE/bedrock-toolkit/internal/cliapp"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
	"github.com/SUSE/bedrock-toolkit/internal/sso"

	bedrocktoolkit "github.com/SUSE/bedrock-toolkit"
)

func run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	a := New("test")
	a.In, a.Out, a.Err = strings.NewReader(""), &out, &errb
	code := a.Main(context.Background(), args)
	return code, out.String(), errb.String()
}

func TestHelpAndVersion(t *testing.T) {
	code, out, _ := run(t, "--help")
	if code != 0 || !strings.Contains(out, "bedrock-admin plan") {
		t.Fatalf("help: code %d\n%s", code, out)
	}
	code, out, _ = run(t, "--version")
	if code != 0 || !strings.Contains(out, "test") {
		t.Fatalf("version: code %d %q", code, out)
	}
}

func TestBadConfigIsError(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "bedrock.yaml")
	if err := os.WriteFile(f, []byte("id: Bad_ID\naccount: 12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errs := run(t, "plan", "-f", f)
	if code != 1 || !strings.Contains(errs, "account:") || !strings.Contains(errs, "id:") {
		t.Fatalf("code %d\n%s", code, errs)
	}
	code, _, _ = run(t, "plan", "-f", filepath.Join(dir, "missing.yaml"))
	if code != 1 {
		t.Fatalf("missing file: code %d", code)
	}
}

func TestUnknownCommandIsError(t *testing.T) {
	if code, _, _ := run(t, "frobnicate"); code != 1 {
		t.Fatalf("code %d", code)
	}
}

func TestConfigureKeepsUsersInclude(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "bedrock.yaml")
	if err := os.WriteFile(f, []byte("id: team\nproduct: p\nblock_direct_calls: {enabled: true}\nusers: !include users.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "users.yaml"), []byte("- email: a@example.test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_PROFILE", "bedrock-admin-test-none")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "none"))
	code, _, errs := run(t, "configure", "--yes", "-f", f, "--account", "123456789012", "--region", "eu-central-1", "--limit", "75")
	if code != 0 {
		t.Fatalf("code %d\n%s", code, errs)
	}
	b, _ := os.ReadFile(f)
	s := string(b)
	for _, want := range []string{"users: !include users.yaml", "id: team", "product: p", "limit_usd: 75", `account: "123456789012"`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	if strings.Contains(s, "block_direct_calls") {
		t.Errorf("configure keeps the removed block_direct_calls:\n%s", s)
	}
}

func TestLegacyBlockWarns(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "bedrock.yaml")
	if err := os.WriteFile(f, []byte("id: acmeprod\naccount: \"123456789012\"\nregion: us-west-2\nproduct: p\n"+
		"models: [us.anthropic.claude-sonnet-4-5-20250929-v1:0]\ndefaults: {limit_usd: 50}\nblock_direct_calls: {enabled: true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &App{Base: &cliapp.Base{File: f, Err: &bytes.Buffer{}}}
	if _, err := a.Load(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.Err.(*bytes.Buffer).String(), "bedrock-admin block") {
		t.Errorf("no warning: %q", a.Err)
	}
}

func TestConfigureNewFileDefaults(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "bedrock.yaml")
	t.Setenv("AWS_PROFILE", "bedrock-admin-test-none")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "none"))
	code, out, errs := run(t, "configure", "--yes", "--dry-run", "-f", f, "--id", "rancher", "--account", "123456789012", "--region", "us-east-1", "--product", "rancher")
	if code != 0 {
		t.Fatalf("code %d\n%s", code, errs)
	}
	for _, want := range []string{"users: []", "bucket: bedrock-cur-123456789012"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if !strings.Contains(out, "models:\n  - us.anthropic.claude-opus-5-5\n") || !strings.Contains(out, "  - us.zai.glm-5.3\n") {
		t.Errorf("a new file starts with the region's baseline models:\n%s", out)
	}
	if _, err := os.Stat(f); err == nil {
		t.Error("--dry-run wrote the file")
	}
}

func TestConfigureNeedsUSOrEURegion(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_PROFILE", "bedrock-admin-test-none")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "none"))
	f := filepath.Join(dir, "bedrock.yaml")
	code, _, errs := run(t, "configure", "--yes", "--dry-run", "-f", f, "--id", "rancher", "--account", "123456789012", "--region", "ap-northeast-1", "--product", "rancher")
	if code == 0 || !strings.Contains(errs, "US or EU region") || !strings.Contains(errs, "--model") {
		t.Fatalf("ap-northeast-1 without --model: %d\n%s", code, errs)
	}
	code, out, errs := run(t, "configure", "--yes", "--dry-run", "-f", f, "--id", "rancher", "--account", "123456789012",
		"--region", "ap-northeast-1", "--product", "rancher", "--model", "global.anthropic.claude-sonnet-5-5")
	if code != 0 || !strings.Contains(out, "region: ap-northeast-1") || !strings.Contains(out, "  - global.anthropic.claude-sonnet-5-5\n") {
		t.Fatalf("ap-northeast-1 with --model: %d\n%s\n%s", code, out, errs)
	}
}

func TestConfigureNeedsIDAndProduct(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_PROFILE", "bedrock-admin-test-none")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "none"))
	code, out, errs := run(t, "configure", "--yes", "--dry-run", "-f", filepath.Join(dir, "bedrock.yaml"), "--id", "rancher", "--account", "123456789012", "--region", "eu-west-1")
	if code == 0 || !strings.Contains(errs, "no product: pass --product") {
		t.Fatalf("without --product: %d\n%s\n%s", code, out, errs)
	}
	code, out, errs = run(t, "configure", "--yes", "--dry-run", "-f", filepath.Join(dir, "bedrock.yaml"), "--account", "123456789012", "--region", "eu-west-1", "--product", "rancher")
	if code == 0 || !strings.Contains(errs, "no id: pass --id") {
		t.Fatalf("without --id: %d\n%s\n%s", code, out, errs)
	}
}

func TestClaudeModels(t *testing.T) {
	for region, want := range map[string]string{
		"us-west-2":      "us.anthropic.claude-opus-5-5,us.anthropic.claude-sonnet-5-5,us.anthropic.claude-haiku-5-5",
		"eu-central-1":   "eu.anthropic.claude-opus-5-5,eu.anthropic.claude-sonnet-5-5,eu.anthropic.claude-haiku-5-5",
		"ap-northeast-1": ",,", // no baseline outside the US and EU
	} {
		opus, sonnet, haiku := config.ClaudeModels(region)
		m := []string{opus, sonnet, haiku}
		if got := strings.Join(m, ","); got != want {
			t.Errorf("%s: %s", region, got)
		}
		for _, id := range m {
			if id != "" && !policy.AllowedModel(id) {
				t.Errorf("%s: personal roles can't call %s", region, id)
			}
		}
	}
}

func TestUsageMonths(t *testing.T) {
	got, err := usageMonths(usageFlags{months: 3, monthsSet: true}, "2026-02")
	if err != nil || strings.Join(got, ",") != "2025-12,2026-01,2026-02" {
		t.Fatal(got, err)
	}
	if got, _ := usageMonths(usageFlags{}, "2026-02"); strings.Join(got, ",") != "2026-02" {
		t.Fatal(got)
	}
	for _, f := range []usageFlags{{month: "2026-03"}, {month: "26-1"}, {month: "2026-01", months: 2, monthsSet: true}, {months: 25, monthsSet: true}, {months: 0, monthsSet: true}} {
		if _, err := usageMonths(f, "2026-02"); err == nil {
			t.Errorf("%+v: no error", f)
		}
	}
	if code, _, errs := run(t, "usage", "a@example.test", "--months", "2"); code != 1 || !strings.Contains(errs, "--month") {
		t.Fatalf("code %d %s", code, errs)
	}
}

func TestUsageProductFlag(t *testing.T) {
	if code, _, errs := run(t, "usage", "--product", "web", "--untracked"); code != 1 || !strings.Contains(errs, "no product") {
		t.Fatalf("code %d %s", code, errs)
	}
	if err := checkUsageFlags(usageFlags{by: "day", months: 2, monthsSet: true}, ""); err == nil || !strings.Contains(err.Error(), "one month") {
		t.Errorf("--by day --months: %v", err)
	}
	if err := checkUsageFlags(usageFlags{by: "day", month: "2026-09"}, "a@x.test"); err != nil {
		t.Error(err)
	}
	if err := checkUsageFlags(usageFlags{by: "product", product: []string{"web"}}, ""); err != nil {
		t.Error(err)
	}
}

func TestUsageCompareFlags(t *testing.T) {
	for _, f := range []usageFlags{{by: "region", compare: "2026-09"}, {by: "model"}, {by: "day", month: "2026-10", compare: "2026-09"}} {
		if err := checkUsageFlags(f, ""); err != nil {
			t.Errorf("%+v: %v", f, err)
		}
	}
	for f, want := range map[*usageFlags]string{
		{by: "user", compare: "2026-09"}:                               "--by product, region",
		{by: "region", compare: "2026-09", months: 2, monthsSet: true}: "not --months",
		{by: "region", compare: "26-9"}:                                "--compare",
		{by: "region", month: "2026-09", compare: "2026-09"}:           "must be before",
		{by: "town"}: "region, model",
	} {
		if err := checkUsageFlags(*f, ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", *f, err, want)
		}
	}
	if err := checkUsageFlags(usageFlags{by: "region"}, "a@x.test"); err == nil {
		t.Error("<email> --by region")
	}
}

func TestShortAWSError(t *testing.T) {
	in := "creating bucket b: operation error S3: CreateBucket, https response error StatusCode: 409, RequestID: R1, HostID: H/1=, api error OperationAborted: try again."
	if got, want := shortAWSError(in), "creating bucket b: OperationAborted: try again."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	in = "creating cost export x: operation error BCM Data Exports: CreateExport, https response error StatusCode: 400, RequestID: 3c, ValidationException: bad"
	if got, want := shortAWSError(in), "creating cost export x: ValidationException: bad"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestEnableModels(t *testing.T) {
	euBaseline := []string{"eu.anthropic.claude-opus-5-5", "eu.anthropic.claude-sonnet-5-5", "eu.anthropic.claude-haiku-5-5"}
	usClaude := []string{"us.anthropic.claude-opus-5-5", "us.anthropic.claude-sonnet-5-5", "us.anthropic.claude-haiku-5-5"}
	usOpenAI := []string{
		"us.openai.gpt-6.3-astra", "us.openai.gpt-6.2-sol", "us.openai.gpt-6.1-sol",
		"us.openai.gpt-6.1-terra", "us.openai.gpt-6-luna",
	}
	// Every setup enables and doctor test-calls the whole baseline, each model from a region of its
	// geography, like the Claude models.
	all := append(append(append(slices.Clone(usClaude), euBaseline...), usOpenAI...), policy.PartnerModels()...)
	c := &config.Config{Region: "eu-west-1"}
	if got := c.EnableModels(); !slices.Equal(got, all) {
		t.Fatalf("EU, no models: %v", got)
	}
	if us := (&config.Config{Region: "us-east-1"}).EnableModels(); !slices.Equal(us, all) {
		t.Fatalf("US, no models: %v", us)
	}
	c.Models = []string{"eu.anthropic.claude-3-7-sonnet-20250219-v1:0", "global.anthropic.claude-opus-5-5"}
	if got := c.EnableModels(); !slices.Equal(got[:2], c.Models) || len(got) != 2+len(all) {
		t.Fatalf("listed first, then the baseline: %v", got)
	}
	for m, want := range map[string]string{"us.anthropic.claude-haiku-5-5": "us-east-1", "eu.x": "eu-west-1", "global.x": "eu-west-1", "anthropic.x": "eu-west-1"} {
		if got := config.ModelRegion("eu-west-1", m); got != want {
			t.Fatalf("region of %s: %s", m, got)
		}
	}
	if got := config.ModelRegion("ap-northeast-1", "eu.x"); got != "eu-central-1" {
		t.Fatalf("eu. from apac: %s", got)
	}
	// The policy allows the whole baseline with every prefix (users may pick another region), and no
	// longer the global. Claude models unless listed.
	allowed := c.AllowedModels()
	for _, m := range append([]string{"us.anthropic.claude-haiku-5-5", "eu.anthropic.claude-haiku-5-5", "us.openai.gpt-6.3-astra", "us.xai.grok-4.7", "us.zai.glm-5.4"}, c.Models...) {
		if !slices.Contains(allowed, m) {
			t.Fatalf("allowed lacks %s: %v", m, allowed)
		}
	}
	if slices.Contains(allowed, "global.anthropic.claude-haiku-5-5") {
		t.Fatalf("global. haiku allowed without listing it: %v", allowed)
	}
	// export keeps the region's baseline and what's listed; the other geography's baseline is allowed anyway.
	want := append(slices.Clone(c.Models), euBaseline...)
	if got := withoutOtherGeoBaseline("eu-west-1", allowed); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("export: %v", got)
	}
}

func TestModelRows(t *testing.T) {
	p := func(id string) btypes.InferenceProfileSummary {
		return btypes.InferenceProfileSummary{InferenceProfileId: aws.String(id), InferenceProfileName: aws.String(id), Status: "ACTIVE"}
	}
	profiles := []btypes.InferenceProfileSummary{
		p("us.anthropic.claude-sonnet-5-5"), p("us.anthropic.claude-fable-1"),
		p("us.anthropic.claude-haiku-5-5"), p("us.openai.gpt-6.2-astra"), p("us.amazon.nova-pro-v1:0"),
	}
	users := func(rows []modelRow) string {
		var s []string
		for _, r := range rows {
			s = append(s, r.ID+"="+r.Users)
		}
		return strings.Join(s, ",")
	}
	if got := users(modelRows(profiles, nil, "")); got != "us.amazon.nova-pro-v1:0=never,us.anthropic.claude-fable-1=never,us.anthropic.claude-haiku-5-5=allowed,us.anthropic.claude-sonnet-5-5=allowed,us.openai.gpt-6.2-astra=allowed" {
		t.Fatalf("no models: %s", got)
	}
	if got := users(modelRows(profiles, []string{"us.anthropic.claude-haiku-5-5"}, "")); got != "us.amazon.nova-pro-v1:0=never,us.anthropic.claude-fable-1=never,us.anthropic.claude-haiku-5-5=allowed,us.anthropic.claude-sonnet-5-5=not listed,us.openai.gpt-6.2-astra=not listed" {
		t.Fatalf("listed: %s", got)
	}
	if got := users(modelRows(profiles, nil, "HAIKU")); got != "us.anthropic.claude-haiku-5-5=allowed" {
		t.Fatalf("filter: %s", got)
	}
	if got := users(modelRows(profiles, nil, "nova")); got != "us.amazon.nova-pro-v1:0=never" {
		t.Fatalf("filter non-Claude: %s", got)
	}
	if got := users(allowedRows(modelRows(profiles, []string{"us.anthropic.claude-haiku-5-5"}, ""))); got != "us.anthropic.claude-haiku-5-5=allowed" {
		t.Fatalf("--allowed: %s", got)
	}
}

func TestPrintModelsAllowedEmpty(t *testing.T) {
	var out bytes.Buffer
	a := &App{Base: &cliapp.Base{Out: &out}}
	if err := a.printModels(&config.Config{Region: "eu-west-1"}, nil, "nova", true); err != nil ||
		out.String() != "No allowed inference profiles in eu-west-1 match \"nova\".\n" {
		t.Fatalf("%v %q", err, out.String())
	}
}

func TestProfileRegions(t *testing.T) {
	m := func(arn string) btypes.InferenceProfileModel {
		return btypes.InferenceProfileModel{ModelArn: aws.String(arn)}
	}
	got := profileRegions([]btypes.InferenceProfileModel{
		m("arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-haiku-5-5"),
		m("arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-haiku-5-5"),
		m("arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-haiku-5-5"),
		m("not-an-arn"),
	})
	if !slices.Equal(got, []string{"us-east-1", "us-west-2"}) {
		t.Fatalf("regions: %v", got)
	}
	for r, want := range map[*modelRow]string{
		{}:                             "-",
		{Regions: []string{anyRegion}}: "any region (global)",
		{Regions: []string{"eu-central-1", "eu-west-1"}}: "eu-central-1 eu-west-1",
	} {
		if got := regionsCell(*r); got != want {
			t.Fatalf("cell %v: %q", r.Regions, got)
		}
	}
}

func TestBaselineModels(t *testing.T) {
	m, err := config.ParseModelsTOML(bedrocktoolkit.ModelsTOML)
	if err != nil || len(m) == 0 {
		t.Fatalf("models.toml: %v, %v", m, err)
	}
	if got := config.BaselineAllGeos(); !slices.Equal(got, m) {
		t.Fatalf("all geos: %v", got)
	}
	for region, want := range map[string]int{"us-east-1": 3 + 5 + len(policy.PartnerModels()), "eu-west-1": 3, "ap-northeast-1": 0} {
		got := config.BaselineModels(region)
		if len(got) != want {
			t.Fatalf("%s: %v", region, got)
		}
		for _, id := range got {
			if !strings.HasPrefix(id, config.Geo(region)) {
				t.Fatalf("%s: %v", region, got)
			}
		}
	}
	got, err := config.ParseModelsTOML([]byte(`models = ["anthropic.claude-haiku-5-5", "us.anthropic.claude-opus-5-5", "us.openai.gpt-6.2-astra", "anthropic.claude-fable-5", "meta.llama3"]`))
	if err != nil || !slices.Equal(got, []string{"anthropic.claude-haiku-5-5", "us.anthropic.claude-opus-5-5", "us.openai.gpt-6.2-astra"}) {
		t.Fatalf("parse: %v, %v", got, err)
	}
}

func TestConfigureBaselineModels(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_PROFILE", "bedrock-admin-test-none")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "none"))
	code, out, errs := run(t, "configure", "--yes", "--dry-run", "-f", filepath.Join(dir, "bedrock.yaml"),
		"--id", "rancher", "--account", "123456789012", "--region", "eu-west-1", "--product", "rancher")
	if code != 0 {
		t.Fatalf("code %d\n%s", code, errs)
	}
	want := "models:\n"
	for _, m := range config.BaselineModels("eu-west-1") {
		want += "  - " + m + "\n"
	}
	if !strings.Contains(out, want) || strings.Contains(out, "global.") {
		t.Fatalf("baseline models:\n%s", out)
	}
	code, out, errs = run(t, "configure", "--yes", "--dry-run", "-f", filepath.Join(dir, "bedrock.yaml"),
		"--id", "rancher", "--account", "123456789012", "--region", "eu-west-1", "--product", "rancher", "--model", "eu.anthropic.claude-opus-5-5")
	if code != 0 || !strings.Contains(out, "models:\n  - eu.anthropic.claude-opus-5-5\n") || strings.Contains(out, "global.") {
		t.Fatalf("--model: %d\n%s\n%s", code, out, errs)
	}
}

func TestConfigureReport(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_PROFILE", "bedrock-admin-test-none")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "none"))
	args := []string{"configure", "--yes", "--dry-run", "-f", filepath.Join(dir, "bedrock.yaml"), "--id", "rancher", "--account", "123456789012", "--region", "eu-west-1", "--product", "rancher"}
	code, out, errs := run(t, append(args, "--report-bucket", "central-reports", "--report-region", "us-east-1")...)
	if code != 0 || !strings.Contains(out, "report:\n  bucket: central-reports\n  region: us-east-1\n") {
		t.Fatalf("report: %d\n%s\n%s", code, out, errs)
	}
	code, _, errs = run(t, append(args, "--report-bucket", "central-reports")...)
	if code == 0 || !strings.Contains(errs, "report.region") {
		t.Fatalf("missing region: %d\n%s", code, errs)
	}
	if _, out, _ := run(t, args...); strings.Contains(out, "report:") {
		t.Fatalf("report: without a bucket:\n%s", out)
	}
}

func TestConfigureSSOCreatesProfile(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "config")
	t.Setenv("AWS_CONFIG_FILE", conf)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	run := func(config string, args ...string) (signedIn, errs string) {
		t.Helper()
		if err := os.WriteFile(conf, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		a := New("test")
		a.In, a.Out, a.Err = strings.NewReader(""), &out, &errb
		a.Login = &sso.Login{Client: func(_ context.Context, profile, region string) (sso.OIDC, error) {
			signedIn = profile + " " + region
			return nil, errors.New("stop")
		}}
		a.Main(context.Background(), args)
		return signedIn, errb.String()
	}
	ssoArgs := []string{"configure", "sso", "--start-url", "https://acme.awsapps.com/start", "--sso-region", "eu-central-1"}
	if got, errs := run("", ssoArgs...); got != " eu-central-1" || !strings.Contains(errs, "stop") {
		t.Errorf("signed in to %q\n%s", got, errs)
	}
	if got, errs := run("", ssoArgs[:4]...); got != "" || !strings.Contains(errs, "--sso-region") {
		t.Errorf("no --sso-region: signed in to %q\n%s", got, errs)
	}
	// configure itself only hints at configure sso.
	cfgArgs := []string{"configure", "--yes", "--dry-run", "-f", filepath.Join(dir, "bedrock.yaml"),
		"--id", "rancher", "--account", "123456789012", "--region", "eu-west-1", "--product", "rancher"}
	if got, errs := run("", cfgArgs...); got != "" || !strings.Contains(errs, "create yours with bedrock-admin configure sso") {
		t.Errorf("configure without a profile: signed in to %q\n%s", got, errs)
	}
	if got, errs := run("", append(cfgArgs, "--profile", "new")...); got != "" || !strings.Contains(errs, "configure sso --profile-name new") {
		t.Errorf("configure --profile new: signed in to %q\n%s", got, errs)
	}
}

func TestConfigureSSO(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "config")
	if err := os.WriteFile(conf, []byte("[sso-session acme]\nsso_start_url = https://acme.awsapps.com/start\nsso_region = eu-central-1\n\n[profile bedrock-admin]\nsso_session = acme\nsso_account_id = 123456789012\nsso_role_name = Admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_PROFILE", "bedrock-admin")
	t.Setenv("AWS_CONFIG_FILE", conf)
	args := []string{"configure", "--yes", "--dry-run", "-f", filepath.Join(dir, "bedrock.yaml"), "--id", "rancher", "--account", "123456789012", "--region", "eu-west-1", "--product", "rancher"}
	code, out, errs := run(t, append(args, "--sso-role", "BedrockUser")...)
	if code != 0 || !strings.Contains(out, "sso:\n  start_url: https://acme.awsapps.com/start\n  region: eu-central-1\n  role: BedrockUser\n") {
		t.Fatalf("from the admin profile: %d\n%s\n%s", code, out, errs)
	}
	if code, out, errs := run(t, append(args, "--sso-start-url", "-")...); code != 0 || strings.Contains(out, "sso:") {
		t.Fatalf("--sso-start-url -: %d\n%s\n%s", code, out, errs)
	}
	if code, _, errs := run(t, append(args, "--sso-start-url", "acme.awsapps.com")...); code == 0 || !strings.Contains(errs, "sso.start_url") {
		t.Fatalf("bad URL: %d\n%s", code, errs)
	}
}

func TestFleetRemoved(t *testing.T) {
	code, _, errs := run(t, "fleet", "report")
	if code == 0 || !strings.Contains(errs, `unknown command "fleet"`) || !strings.Contains(errs, "fleet moved to bedrock-fleet: run bedrock-fleet report") {
		t.Errorf("exit %d, stderr %q", code, errs)
	}
	if _, help, _ := run(t, "--help"); strings.Contains(help, "fleet") {
		t.Errorf("bedrock-admin --help mentions fleet:\n%s", help)
	}
}
