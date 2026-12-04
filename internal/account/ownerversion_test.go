package account

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	ltypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

func TestOlderThan(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v1.6.0", "v2.0.0", true},
		{"v2.0.0", "v2.0.0", false},
		{"v2.1.0", "v2.0.0", false},
		{"v1.10.3", "v1.9.9", false},
		{"v1.9.9", "v1.10.0", true},
		{"v1.6.0-3-gabc123-dirty", "v2.0.0", true},
		{"dev", "v2.0.0", false},
		{"v2", "v2.0.0", false},
	} {
		if got := olderThan(c.a, c.b); got != c.want {
			t.Errorf("olderThan(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestOwnerVersionWarning(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		want string // substring; "" means no warning
	}{
		{"recorded new version", map[string]string{EnvVersion: "v2.1.0"}, ""},
		{"recorded wins over report", map[string]string{EnvVersion: "v2.1.0", EnvReportSetup: `{"version":"v1.6.0"}`}, ""},
		{"old version from report", map[string]string{EnvReportSetup: `{"version":"v1.6.0"}`},
			"team1, the owner of this cost export, was last applied with bedrock-admin v1.6.0, which deletes it on uninstall or move; ask team1's admins to upgrade to v2.0.0 or later"},
		{"v2.0.0 from report", map[string]string{EnvReportSetup: `{"version":"v2.0.0"}`}, ""},
		{"dev build", map[string]string{EnvVersion: "dev"}, ""},
		{"unknown", map[string]string{EnvID: "team1"}, "can't tell which bedrock-admin last applied team1"},
		{"no environment", nil, "can't tell"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := ownerVersionWarning("team1", c.env)
			if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

type fakeLambdaEnv struct {
	env   map[string]string
	found bool
}

func (f fakeLambdaEnv) GetFunctionConfiguration(_ context.Context, _ *lambda.GetFunctionConfigurationInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error) {
	if !f.found {
		return nil, &ltypes.ResourceNotFoundException{}
	}
	return &lambda.GetFunctionConfigurationOutput{Environment: &ltypes.EnvironmentResponse{Variables: f.env}}, nil
}

func TestOwnerWarning(t *testing.T) {
	ctx := context.Background()
	if w, err := ownerWarning(ctx, fakeLambdaEnv{}, "team1"); err != nil || w != "" {
		t.Fatalf("no Lambda: %q %v", w, err)
	}
	if w, err := ownerWarning(ctx, fakeLambdaEnv{found: true, env: map[string]string{EnvVersion: "v1.6.0"}}, "team1"); err != nil || !strings.Contains(w, "v1.6.0") {
		t.Fatalf("old owner: %q %v", w, err)
	}
}
