package fleetcli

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
	var got string
	var o bytes.Buffer
	a := New("test")
	a.In, a.Out, a.Err = strings.NewReader(""), &o, &o
	a.Web = &weblogin.Command{Load: func(_ context.Context, p string) (aws.Config, error) {
		got = p
		return aws.Config{}, errors.New("stop")
	}}
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com", "--profile", "central"}); code != 1 || got != "central" {
		t.Fatalf("code %d profile %q: %s", code, got, o.String())
	}
}

func TestWebLoginSelectsProfileInteractively(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")
	credsPath := filepath.Join(dir, "credentials")
	if err := os.WriteFile(cfgPath, []byte("[profile central]\nsso_account_id = 111122223333\nregion = us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", cfgPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credsPath)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")

	var got string
	var out, errb bytes.Buffer
	a := New("test")
	a.In, a.Out, a.Err = strings.NewReader("1\n"), &out, &errb
	a.Terminal = func() bool { return true }
	a.Web = &weblogin.Command{Load: func(_ context.Context, p string) (aws.Config, error) {
		got = p
		return aws.Config{}, errors.New("stop")
	}}
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com"}); code != 1 || got != "central" {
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
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com"}); code != 1 || got != "" || !strings.Contains(errb.String(), "central") {
		t.Fatalf("non-interactive: code %d profile %q\nerr:%s", code, got, errb.String())
	}
}

func TestWebLoginResolveView(t *testing.T) {
	t.Setenv("AWS_PROFILE", "central")
	var got *weblogin.View
	var o bytes.Buffer
	a := New("test")
	a.In, a.Out, a.Err = strings.NewReader(""), &o, &o
	a.Web = &weblogin.Command{Load: func(_ context.Context, _ string) (aws.Config, error) {
		v, err := a.Web.ResolveView()
		if err != nil {
			return aws.Config{}, err
		}
		got = v
		return aws.Config{}, errors.New("stop")
	}}
	a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com"})
	if got == nil || got.Kind != weblogin.ViewFleet {
		t.Fatalf("view = %+v, want fleet", got)
	}
}
