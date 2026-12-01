package usercli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

func TestWebLoginProfile(t *testing.T) {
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
}
