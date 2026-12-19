package admincli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

func TestWebLoginUsesGlobalProfile(t *testing.T) {
	t.Setenv("AWS_PROFILE", "")
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "bedrock.yaml")
	if err := os.WriteFile(cfgFile, []byte("account: \"111122223333\"\nregion: us-east-1\nid: team\nproduct: team\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEDROCK_ADMIN_CONFIG", cfgFile)
	var got string
	var o bytes.Buffer
	a := New("test")
	a.In, a.Out, a.Err = strings.NewReader(""), &o, &o
	a.Web = &weblogin.Command{Load: func(_ context.Context, p string) (aws.Config, error) {
		got = p
		return aws.Config{}, errors.New("stop")
	}}
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com", "--profile", "team-admin"}); code != 1 || got != "team-admin" {
		t.Fatalf("code %d profile %q: %s", code, got, o.String())
	}
}

func TestWebLoginUsesConfigProfile(t *testing.T) {
	t.Setenv("AWS_PROFILE", "")
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "bedrock.yaml")
	content := "account: \"111122223333\"\nregion: us-east-1\nprofile: acct-admin\nid: team\nproduct: team\n"
	if err := os.WriteFile(cfgFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// Explicit -f uses profile: from the config file.
	var got string
	var o bytes.Buffer
	a := New("test")
	a.In, a.Out, a.Err = strings.NewReader(""), &o, &o
	a.Web = &weblogin.Command{Load: func(_ context.Context, p string) (aws.Config, error) {
		got = p
		return aws.Config{}, errors.New("stop")
	}}
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com", "-f", cfgFile}); code != 1 || got != "acct-admin" {
		t.Fatalf("explicit -f: code %d profile %q: %s", code, got, o.String())
	}

	// Default config via BEDROCK_ADMIN_CONFIG is also honored when --profile is unset.
	t.Setenv("BEDROCK_ADMIN_CONFIG", cfgFile)
	got = ""
	o.Reset()
	a = New("test")
	a.In, a.Out, a.Err = strings.NewReader(""), &o, &o
	a.Web = &weblogin.Command{Load: func(_ context.Context, p string) (aws.Config, error) {
		got = p
		return aws.Config{}, errors.New("stop")
	}}
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com"}); code != 1 || got != "acct-admin" {
		t.Fatalf("default config: code %d profile %q: %s", code, got, o.String())
	}

	// Explicit -f to a missing file fails instead of silently falling back.
	got = ""
	o.Reset()
	a = New("test")
	a.In, a.Out, a.Err = strings.NewReader(""), &o, &o
	a.Web = &weblogin.Command{Load: func(_ context.Context, p string) (aws.Config, error) {
		got = p
		return aws.Config{}, errors.New("stop")
	}}
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com", "-f", filepath.Join(dir, "missing.yaml")}); code != 1 || got != "" {
		t.Fatalf("missing -f: code %d profile %q: %s", code, got, o.String())
	}
}

func TestWebLoginSelectsProfileInteractively(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")
	credsPath := filepath.Join(dir, "credentials")
	if err := os.WriteFile(cfgPath, []byte("[profile team-admin]\nsso_account_id = 111122223333\nregion = us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(dir, "bedrock.yaml")
	if err := os.WriteFile(cfgFile, []byte("account: \"111122223333\"\nregion: us-east-1\nid: team\nproduct: team\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", cfgPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credsPath)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("BEDROCK_ADMIN_CONFIG", cfgFile)

	var got string
	var out, errb bytes.Buffer
	a := New("test")
	a.In, a.Out, a.Err = strings.NewReader("1\n"), &out, &errb
	a.Terminal = func() bool { return true }
	a.Web = &weblogin.Command{Load: func(_ context.Context, p string) (aws.Config, error) {
		got = p
		return aws.Config{}, errors.New("stop")
	}}
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com"}); code != 1 || got != "team-admin" {
		t.Fatalf("interactive: code %d profile %q\nout:%s\nerr:%s", code, got, out.String(), errb.String())
	}

	// Non-interactive fails cleanly listing configured profiles.
	got = ""
	out.Reset()
	errb.Reset()
	a = New("test")
	a.In, a.Out, a.Err = strings.NewReader("1\n"), &out, &errb
	a.Terminal = func() bool { return false }
	a.Web = &weblogin.Command{Load: func(_ context.Context, p string) (aws.Config, error) {
		got = p
		return aws.Config{}, errors.New("stop")
	}}
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com"}); code != 1 || got != "" || !strings.Contains(errb.String(), "team-admin") {
		t.Fatalf("non-interactive: code %d profile %q\nerr:%s", code, got, errb.String())
	}
}

func TestWebLoginHelpAndMissingURL(t *testing.T) {
	t.Setenv(weblogin.URLEnv, "")
	var out, errb bytes.Buffer
	a := New("test")
	a.In, a.Out, a.Err = strings.NewReader(""), &out, &errb
	if code := a.Main(context.Background(), []string{"web", "login", "--help"}); code != 0 {
		t.Fatalf("help exit %d: %s", code, errb.String())
	}
	help := out.String()
	for _, want := range []string{"bedrock-admin web login", "bedrock-fleet web login", "view filter, not a security boundary", "--no-browser"} {
		if !strings.Contains(help, want) {
			t.Errorf("help missing %q:\n%s", want, help)
		}
	}
	if strings.Contains(help, "--account") {
		t.Errorf("help should not advertise removed --account flag:\n%s", help)
	}

	out.Reset()
	errb.Reset()
	if code := a.Main(context.Background(), []string{"web", "login"}); code != 1 || !strings.Contains(errb.String(), weblogin.URLEnv) {
		t.Fatalf("missing URL: code %d err:%s", code, errb.String())
	}
}

func TestWebLoginResolveView(t *testing.T) {
	t.Setenv("AWS_PROFILE", "p")
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "bedrock.yaml")
	content := "account: \"111122223333\"\nregion: us-east-1\nprofile: acct-admin\nid: team-a\nproduct: team\n"
	if err := os.WriteFile(cfgFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	runView := func(args ...string) (*weblogin.View, string) {
		t.Helper()
		var got *weblogin.View
		var out, errb bytes.Buffer
		a := New("test")
		a.In, a.Out, a.Err = strings.NewReader(""), &out, &errb
		cmd := &weblogin.Command{
			Load: func(_ context.Context, _ string) (aws.Config, error) {
				v, err := a.Web.ResolveView()
				if err != nil {
					return aws.Config{}, err
				}
				got = v
				return aws.Config{}, errors.New("stop")
			},
		}
		a.Web = cmd
		a.Main(context.Background(), append([]string{"web", "login", "https://fleet.example.com"}, args...))
		return got, errb.String()
	}

	// With bedrock.yaml: sends kind=setup with account and canonical id.
	t.Setenv("BEDROCK_ADMIN_CONFIG", cfgFile)
	v, _ := runView()
	if v == nil || v.Kind != weblogin.ViewSetup || v.Account != "111122223333" || v.ID != "teama" {
		t.Fatalf("with bedrock.yaml: got %+v", v)
	}

	// Without bedrock.yaml: exits with an error directing the user to a setup directory or bedrock-fleet web login.
	t.Setenv("BEDROCK_ADMIN_CONFIG", filepath.Join(dir, "missing.yaml"))
	v, errOut := runView()
	if v != nil || !strings.Contains(errOut, "bedrock-fleet web login") || !strings.Contains(errOut, "bedrock.yaml") {
		t.Fatalf("without bedrock.yaml: got view=%+v err=%q", v, errOut)
	}
}
