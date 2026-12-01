package fleetcli

import (
	"bytes"
	"context"
	"errors"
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
