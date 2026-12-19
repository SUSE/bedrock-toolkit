package usercli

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

func TestWebLoginProfile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	for _, tc := range []struct{ env, flag, want string }{
		{"", "", DefaultProfile},
		{"mine", "", "mine"},
		{"mine", "other", "other"},
	} {
		t.Setenv("AWS_PROFILE", tc.env)
		var got string
		var o bytes.Buffer
		a := &App{Version: "test", In: strings.NewReader(""), Out: &o, Err: &o, Web: &weblogin.Command{
			Load: func(_ context.Context, p string) (aws.Config, error) {
				got = p
				return aws.Config{}, errors.New("stop")
			},
		}}
		args := []string{"web", "login", "https://fleet.example.com"}
		if tc.flag != "" {
			args = append(args, "--profile", tc.flag)
		}
		if code := a.Main(context.Background(), args); code != 1 || got != tc.want {
			t.Errorf("env %q flag %q: code %d profile %q, want %q (%s)", tc.env, tc.flag, code, got, tc.want, o.String())
		}
	}

	// Interactive selection when [profile bedrock] and [default] are absent but other profiles exist.
	cfgPath := filepath.Join(dir, "config")
	if err := os.WriteFile(cfgPath, []byte("[profile team]\nsso_account_id = 111122223333\nregion = us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_PROFILE", "")
	var got string
	var o bytes.Buffer
	a := &App{
		Version:  "test",
		In:       strings.NewReader("1\n"),
		Out:      &o,
		Err:      &o,
		Terminal: func() bool { return true },
		Web: &weblogin.Command{
			Load: func(_ context.Context, p string) (aws.Config, error) {
				got = p
				return aws.Config{}, errors.New("stop")
			},
		},
	}
	if code := a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com"}); code != 1 || got != "team" {
		t.Errorf("interactive: code %d profile %q (%s)", code, got, o.String())
	}
}

func TestWebLoginResolveView(t *testing.T) {
	t.Setenv("AWS_PROFILE", "bedrock")
	var got *weblogin.View
	var o bytes.Buffer
	a := &App{Version: "test", In: strings.NewReader(""), Out: &o, Err: &o}
	a.Web = &weblogin.Command{
		Load: func(_ context.Context, _ string) (aws.Config, error) {
			v, err := a.Web.ResolveView()
			if err != nil {
				return aws.Config{}, err
			}
			got = v
			return aws.Config{}, errors.New("stop")
		},
	}
	a.Main(context.Background(), []string{"web", "login", "https://fleet.example.com"})
	if got == nil || got.Kind != weblogin.ViewUser {
		t.Fatalf("view = %+v, want user", got)
	}
}
