package account

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// SharingVersion is the first release that knows about shared cost exports. An older bedrock-admin
// deletes a shared export when it uninstalls or moves the owner.
const SharingVersion = "v2.0.0"

// parseVersion reads vMAJOR.MINOR.PATCH, ignoring any -suffix such as git describe's; ok is false
// for anything else (a dev build, say).
func parseVersion(v string) (out [3]int, ok bool) {
	v, _, _ = strings.Cut(strings.TrimPrefix(v, "v"), "-")
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// olderThan reports whether version a is a release before b; false when either isn't a release.
func olderThan(a, b string) bool {
	va, okA := parseVersion(a)
	vb, okB := parseVersion(b)
	if !okA || !okB {
		return false
	}
	for i := range va {
		if va[i] != vb[i] {
			return va[i] < vb[i]
		}
	}
	return false
}

// appliedVersion is the bedrock-admin version that last applied a setup, from its Lambda's
// environment: BEDROCK_ADMIN_VERSION, else the central report settings' version; "" when neither
// says.
func appliedVersion(env map[string]string) string {
	if v := env[EnvVersion]; v != "" {
		return v
	}
	var s fleet.Setup
	if r := env[EnvReportSetup]; r != "" && json.Unmarshal([]byte(r), &s) == nil {
		return s.Version
	}
	return ""
}

// ownerVersionWarning warns a reader of owner's cost export when owner was last applied by a
// bedrock-admin older than SharingVersion, or when that can't be told. "" when it's fine, or when
// owner has no Lambda to read.
func ownerVersionWarning(owner string, env map[string]string) string {
	v := appliedVersion(env)
	switch {
	case v == "":
		return fmt.Sprintf("can't tell which bedrock-admin last applied %s, the owner of this cost export; "+
			"one older than %s deletes it on uninstall or move, so make sure %s's admins use %s or later "+
			"(their next apply records the version)", owner, SharingVersion, owner, SharingVersion)
	case olderThan(v, SharingVersion):
		return fmt.Sprintf("%s, the owner of this cost export, was last applied with bedrock-admin %s, "+
			"which deletes it on uninstall or move; ask %s's admins to upgrade to %s or later", owner, v, owner, SharingVersion)
	}
	return ""
}

// ownerWarning reads owner's Lambda and returns ownerVersionWarning for it.
func ownerWarning(ctx context.Context, l lambdaReader, owner string) (string, error) {
	f, err := l.GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{FunctionName: aws.String(policy.LambdaName(owner))})
	if awsx.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading Lambda %s: %w", policy.LambdaName(owner), err)
	}
	var env map[string]string
	if f.Environment != nil {
		env = f.Environment.Variables
	}
	return ownerVersionWarning(owner, env), nil
}
