package admincli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/cliapp"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
)

func empty403Err() error {
	return &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 403}},
			Err:      &smithy.GenericAPIError{Code: "AccessDeniedException", Message: ""},
		},
	}
}

func accessDeniedWithMsg(msg string) error {
	return &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 403}},
			Err:      &smithy.GenericAPIError{Code: "AccessDeniedException", Message: msg},
		},
	}
}

func TestStep15AvailabilityPassed(t *testing.T) {
	if step15AvailabilityPassed(nil) {
		t.Error("empty items should not report availability passed")
	}
	if !step15AvailabilityPassed([]*plan.Item{
		{Step: "1.5", Target: "data retention", Op: plan.Info},
		{Step: "1.5", Target: "model us.anthropic.claude-sonnet-4-5-20250929-v1:0", Op: plan.OK},
		{Step: "1.5", Target: "model us.anthropic.claude-haiku-4-5-20251001-v1:0", Op: plan.Update},
		{Step: "1.5", Target: "model us.openai.gpt-6-2-sol (in us-east-1)", Op: plan.Create, Details: []string{"first call"}, Notes: []string{account.ModelPendingAgreement}},
		{Step: "1.5", Target: "model us.amazon.nova-pro-v1:0 (in us-east-1)", Op: plan.Create, Details: []string{"first call"}, Notes: []string{account.ModelPendingEntitlement}},
	}) {
		t.Error("expected OK, Update, and first-call pending agreement/entitlement model items to pass availability")
	}
	for _, tc := range []struct {
		name string
		item *plan.Item
	}{
		{"unavailable in region", &plan.Item{Step: "1.5", Target: "model b", Op: plan.Create, Details: []string{"first call"}, Notes: []string{"not available in this region"}}},
		{"not authorized", &plan.Item{Step: "1.5", Target: "model b", Op: plan.Create, Details: []string{"first call"}, Notes: []string{"not authorized (model access use-case form)"}}},
		{"create without reason", &plan.Item{Step: "1.5", Target: "model b", Op: plan.Create}},
		{"conflict", &plan.Item{Step: "1.5", Target: "model b", Op: plan.Conflict}},
		{"info", &plan.Item{Step: "1.5", Target: "model b", Op: plan.Info}},
	} {
		if step15AvailabilityPassed([]*plan.Item{
			{Step: "1.5", Target: "model a", Op: plan.OK},
			tc.item,
		}) {
			t.Errorf("%s should fail availability check", tc.name)
		}
	}
}

func TestDoctorModelChecksAllEmpty403Collapsed(t *testing.T) {
	models := []string{
		"eu.anthropic.claude-sonnet-4-5-20250929-v1:0",
		"eu.anthropic.claude-haiku-4-5-20251001-v1:0",
		"us.openai.gpt-6-2-sol",
	}
	caller := "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSAdministratorAccess_abc/achen@example.com"
	checks, policyDenied := modelChecks(context.Background(), models, "eu-central-1", caller, "111122223333", []string{"AWSAdministratorAccess", "AWSPowerUserAccess"}, true,
		func(context.Context, string, string) error { return empty403Err() })

	if !policyDenied {
		t.Fatal("expected policyDenied=true")
	}
	if len(checks) != 1 {
		t.Fatalf("got %d checks, want 1 collapsed check: %+v", len(checks), checks)
	}
	ch := checks[0]
	if ch.OK {
		t.Fatalf("expected failed check, got OK: %+v", ch)
	}
	if ch.Name != "models (3)" {
		t.Errorf("Name = %q, want %q", ch.Name, "models (3)")
	}
	for _, want := range []string{
		caller,
		"denied by policy",
		"Step 1.5 availability passed",
	} {
		if !strings.Contains(ch.Detail, want) {
			t.Errorf("Detail missing %q:\n%s", want, ch.Detail)
		}
	}
	for _, want := range []string{
		"bedrock-personal-role-only-111122223333",
		"--admin-permission-set",
		"budgets:managed",
		"bedrock doctor",
		"list-policies-for-target --target-id 111122223333 --filter SERVICE_CONTROL_POLICY",
		"describe-policy",
		"admin-guide.md#troubleshooting-model-calls-denied-by-policy",
	} {
		if !strings.Contains(ch.Fix, want) {
			t.Errorf("Fix missing %q:\n%s", want, ch.Fix)
		}
	}
	if strings.Contains(ch.Fix, "Bedrock console") {
		t.Errorf("collapsed policy-denied fix must not mention Bedrock console:\n%s", ch.Fix)
	}
}

func TestDoctorMixOfOKAndFirstCallPendingCollapsesAndRewritesFix(t *testing.T) {
	items := []*plan.Item{
		{Step: "1.4", Target: "Lambda bedrock-monthly-unpause-team", Op: plan.Update, Details: []string{"update code"}},
		{Step: "1.5", Target: "model eu.anthropic.claude-sonnet-4-5-20250929-v1:0", Op: plan.OK},
		{Step: "1.5", Target: "model us.openai.gpt-6-2-sol (in us-east-1)", Op: plan.Create, Details: []string{"first call"}, Notes: []string{account.ModelPendingAgreement}},
		{Step: "1.5", Target: "model us.openai.gpt-6-1-sol (in us-east-1)", Op: plan.Create, Details: []string{"first call"}, Notes: []string{account.ModelPendingEntitlement}},
	}
	models := []string{
		"eu.anthropic.claude-sonnet-4-5-20250929-v1:0",
		"us.openai.gpt-6-2-sol",
		"us.openai.gpt-6-1-sol",
	}
	caller := "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSAdministratorAccess_abc/achen@example.com"

	out := planItemChecks(items)
	availabilityOK := step15AvailabilityPassed(items)
	if !availabilityOK {
		t.Fatal("expected availabilityOK=true for mix of OK and first-call pending items")
	}
	mChecks, policyDenied := modelChecks(context.Background(), models, "eu-central-1", caller, "111122223333", []string{"AWSAdministratorAccess"}, availabilityOK,
		func(context.Context, string, string) error { return empty403Err() })
	if !policyDenied {
		t.Fatal("expected policyDenied=true")
	}
	rewriteFirstCallFixes(out, items)
	out = append(out, mChecks...)

	if len(out) != 5 {
		t.Fatalf("got %d checks, want 5 (4 plan items + 1 collapsed models check): %+v", len(out), out)
	}
	// Non-1.5 pending item keeps bedrock-admin apply fix.
	if out[0].Fix != "bedrock-admin apply" {
		t.Errorf("non-1.5 Lambda fix = %q, want %q", out[0].Fix, "bedrock-admin apply")
	}
	// OK Step 1.5 model stays OK.
	if !out[1].OK {
		t.Errorf("OK model check should stay OK: %+v", out[1])
	}
	// First-call pending Step 1.5 models point to the policy-denied models check below.
	for _, idx := range []int{2, 3} {
		if out[idx].OK {
			t.Errorf("first-call check %d should be FAIL: %+v", idx, out[idx])
		}
		if out[idx].Fix != firstCallPolicyDeniedFix {
			t.Errorf("first-call check %d Fix = %q, want %q", idx, out[idx].Fix, firstCallPolicyDeniedFix)
		}
	}
	// Collapsed models check at the end.
	if out[4].Name != "models (3)" || out[4].OK {
		t.Errorf("unexpected collapsed check: %+v", out[4])
	}
}

func TestDoctorModelChecksKeepsPerModelOnPartialOrNonEmpty(t *testing.T) {
	models := []string{"eu.anthropic.claude-sonnet-4-5-20250929-v1:0", "eu.anthropic.claude-haiku-4-5-20251001-v1:0"}
	caller := "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSAdministratorAccess_abc/achen@example.com"

	t.Run("partial failure", func(t *testing.T) {
		checks, policyDenied := modelChecks(context.Background(), models, "eu-central-1", caller, "111122223333", nil, true,
			func(_ context.Context, _, m string) error {
				if strings.Contains(m, "haiku") {
					return empty403Err()
				}
				return nil
			})
		if policyDenied {
			t.Fatal("expected policyDenied=false")
		}
		if len(checks) != 2 {
			t.Fatalf("got %d checks, want 2", len(checks))
		}
		if !checks[0].OK || checks[1].OK {
			t.Fatalf("unexpected statuses: %+v", checks)
		}
		if !strings.Contains(checks[1].Fix, "Bedrock console") {
			t.Errorf("expected generic per-model fix, got %q", checks[1].Fix)
		}
	})

	t.Run("non-empty access denied message", func(t *testing.T) {
		checks, policyDenied := modelChecks(context.Background(), models, "eu-central-1", caller, "111122223333", nil, true,
			func(_ context.Context, _, m string) error {
				if strings.Contains(m, "haiku") {
					return accessDeniedWithMsg("You don't have access to the model with the specified model ID.")
				}
				return empty403Err()
			})
		if policyDenied {
			t.Fatal("expected policyDenied=false")
		}
		if len(checks) != 2 {
			t.Fatalf("got %d checks, want 2", len(checks))
		}
		if !strings.Contains(checks[1].Detail, "You don't have access") {
			t.Errorf("expected specific error detail, got %q", checks[1].Detail)
		}
		if !strings.Contains(checks[0].Fix, "Bedrock console") {
			t.Errorf("expected generic per-model fix, got %q", checks[0].Fix)
		}
	})

	t.Run("availability did not pass", func(t *testing.T) {
		checks, policyDenied := modelChecks(context.Background(), models, "eu-central-1", caller, "111122223333", nil, false,
			func(context.Context, string, string) error { return empty403Err() })
		if policyDenied {
			t.Fatal("expected policyDenied=false")
		}
		if len(checks) != 2 {
			t.Fatalf("got %d checks, want 2 when availabilityOK=false", len(checks))
		}
	})
}

func TestApplyStep15ModelFailureDoesNotBlockUsers(t *testing.T) {
	caller := "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSAdministratorAccess_abc/achen@example.com"
	lambdaApplied, userApplied := false, false

	newPlan := func() *plan.Plan {
		lambdaApplied, userApplied = false, false
		p := &plan.Plan{}
		p.Add(
			&plan.Item{
				Section: "account", Step: "1.4", Target: "Lambda bedrock-monthly-unpause-team", Op: plan.Update,
				Details: []string{"update code"},
				Apply:   func(context.Context) error { lambdaApplied = true; return nil },
			},
			&plan.Item{
				Section: "account", Step: "1.5", Target: "model eu.anthropic.claude-sonnet-4-5-20250929-v1:0", Op: plan.Create,
				Details: []string{"first call"},
				Apply: func(context.Context) error {
					return fmt.Errorf("first call to eu.anthropic.claude-sonnet-4-5-20250929-v1:0: %w", empty403Err())
				},
			},
			&plan.Item{
				Section: "users", Target: "alice@example.com", Email: "alice@example.com", Op: plan.Create,
				Details: []string{"create role, budget"},
				Apply:   func(context.Context) error { userApplied = true; return nil },
			},
		)
		return p
	}

	t.Run("text output", func(t *testing.T) {
		var out, errb bytes.Buffer
		a := &App{Base: &cliapp.Base{Out: &out, Err: &errb}}
		err := a.apply(context.Background(), newPlan(), caller, "111122223333", func(context.Context) []string {
			return []string{"AWSAdministratorAccess", "AWSPowerUserAccess"}
		})
		var ee *cli.ExitError
		if !errors.As(err, &ee) || ee.Code != cli.Error {
			t.Fatalf("err = %v, want ExitError(Error)", err)
		}
		if !lambdaApplied || !userApplied {
			t.Fatalf("expected Lambda (%v) and user (%v) to both be applied", lambdaApplied, userApplied)
		}
		got := out.String()
		for _, want := range []string{
			"Done: 1 created, 1 changed. 1 failed.",
			"Step 1.5 model eu.anthropic.claude-sonnet-4-5-20250929-v1:0",
			"Hint:",
			"bedrock-personal-role-only-111122223333",
			"You are signed in with permission set AWSAdministratorAccess",
			"budgets:managed",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("apply output missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("json output", func(t *testing.T) {
		var out, errb bytes.Buffer
		a := &App{Base: &cliapp.Base{Out: &out, Err: &errb, JSON: true}}
		err := a.apply(context.Background(), newPlan(), caller, "111122223333", func(context.Context) []string {
			return []string{"AWSAdministratorAccess"}
		})
		var ee *cli.ExitError
		if !errors.As(err, &ee) || ee.Code != cli.Error {
			t.Fatalf("err = %v, want ExitError(Error)", err)
		}
		if !userApplied {
			t.Fatal("user item must still be applied in json mode")
		}
		var res ApplyJSON
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, out.String())
		}
		if !strings.Contains(res.Hint, "bedrock-personal-role-only-111122223333") {
			t.Errorf("expected SCP hint in ApplyJSON, got %q", res.Hint)
		}
		if len(res.Pending) != 0 {
			t.Errorf("expected 0 pending items, got %d", len(res.Pending))
		}
	})
}

func TestApplyOtherAccountFailureStillBlocksUsers(t *testing.T) {
	userApplied := false
	p := &plan.Plan{}
	p.Add(
		&plan.Item{
			Section: "account", Step: "1.4", Target: "Lambda bedrock-monthly-unpause-team", Op: plan.Update,
			Details: []string{"update code"},
			Apply:   func(context.Context) error { return errors.New("boom") },
		},
		&plan.Item{
			Section: "users", Target: "alice@example.com", Email: "alice@example.com", Op: plan.Create,
			Details: []string{"create role, budget"},
			Apply:   func(context.Context) error { userApplied = true; return nil },
		},
	)
	var out, errb bytes.Buffer
	a := &App{Base: &cliapp.Base{Out: &out, Err: &errb}}
	err := a.apply(context.Background(), p, "", "111122223333", nil)
	var ee *cli.ExitError
	if !errors.As(err, &ee) || ee.Code != cli.Error {
		t.Fatalf("err = %v, want ExitError(Error)", err)
	}
	if userApplied {
		t.Fatal("non-1.5 account failure must still skip users")
	}
	if !strings.Contains(out.String(), "not applied: the account setup failed") {
		t.Errorf("expected pending user notice:\n%s", out.String())
	}
}

func TestPolicyDeniedFixVariants(t *testing.T) {
	const acct = "111122223333"
	for _, tc := range []struct {
		name    string
		caller  string
		ssoSets []string
		want    []string
		notWant []string
	}{
		{
			name:    "non-default SSO caller with default-exempt set present",
			caller:  "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSPowerUserAccess_0a1b/achen@example.com",
			ssoSets: []string{"AWSAdministratorAccess", "AWSPowerUserAccess"},
			want: []string{
				"You are signed in with permission set AWSPowerUserAccess",
				"sign in with AWSAdministratorAccess (which exists in this account)",
				"update the block's exemption to include AWSPowerUserAccess",
				"budgets:managed",
			},
		},
		{
			name:    "AWSAdministratorAccess caller with no BedrockAdmin in account (mlmqe case)",
			caller:  "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSAdministratorAccess_0a1b/achen@example.com",
			ssoSets: []string{"AWSAdministratorAccess", "AWSPowerUserAccess"},
			want: []string{
				"You are signed in with permission set AWSAdministratorAccess",
				"ask your Organizations admin to assign BedrockAdmin to this account",
				"update the block's exemption to include AWSAdministratorAccess",
				"budgets:managed",
			},
			notWant: []string{
				"assign BedrockAdmin or AWSAdministratorAccess",
				"sign in with BedrockAdmin",
			},
		},
		{
			name:    "AWSAdministratorAccess caller with BedrockAdmin also in account",
			caller:  "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSAdministratorAccess_0a1b/achen@example.com",
			ssoSets: []string{"AWSAdministratorAccess", "BedrockAdmin"},
			want: []string{
				"You are signed in with permission set AWSAdministratorAccess",
				"sign in with BedrockAdmin (which exists in this account)",
				"update the block's exemption to include AWSAdministratorAccess",
				"budgets:managed",
			},
		},
		{
			name:    "custom SSO caller with no default-exempt set in account",
			caller:  "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_TeamAdmin_0a1b/achen@example.com",
			ssoSets: []string{"TeamAdmin", "Developer"},
			want: []string{
				"You are signed in with permission set TeamAdmin",
				"ask your Organizations admin to assign BedrockAdmin or AWSAdministratorAccess to this account",
				"update the block's exemption to include TeamAdmin",
				"budgets:managed",
			},
		},
		{
			name:    "non-SSO IAM user caller with default-exempt set present",
			caller:  "arn:aws:iam::111122223333:user/admin",
			ssoSets: []string{"BedrockAdmin"},
			want: []string{
				"Sign in with BedrockAdmin (which exists in this account)",
				"budgets:managed",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := policyDeniedFix(tc.caller, acct, tc.ssoSets)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in:\n%s", w, got)
				}
			}
			for _, nw := range tc.notWant {
				if strings.Contains(got, nw) {
					t.Errorf("unexpected %q in:\n%s", nw, got)
				}
			}
		})
	}
}
