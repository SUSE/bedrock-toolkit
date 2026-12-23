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
	}) {
		t.Error("expected OK and Update model items to pass availability")
	}
	for _, op := range []plan.Op{plan.Create, plan.Conflict, plan.Info} {
		if step15AvailabilityPassed([]*plan.Item{
			{Step: "1.5", Target: "model a", Op: plan.OK},
			{Step: "1.5", Target: "model b", Op: op},
		}) {
			t.Errorf("op %q should fail availability check", op)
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
	checks := modelChecks(context.Background(), models, "eu-central-1", caller, "111122223333", true,
		func(context.Context, string, string) error { return empty403Err() })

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

func TestDoctorModelChecksKeepsPerModelOnPartialOrNonEmpty(t *testing.T) {
	models := []string{"eu.anthropic.claude-sonnet-4-5-20250929-v1:0", "eu.anthropic.claude-haiku-4-5-20251001-v1:0"}
	caller := "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSAdministratorAccess_abc/achen@example.com"

	t.Run("partial failure", func(t *testing.T) {
		checks := modelChecks(context.Background(), models, "eu-central-1", caller, "111122223333", true,
			func(_ context.Context, _, m string) error {
				if strings.Contains(m, "haiku") {
					return empty403Err()
				}
				return nil
			})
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
		checks := modelChecks(context.Background(), models, "eu-central-1", caller, "111122223333", true,
			func(_ context.Context, _, m string) error {
				if strings.Contains(m, "haiku") {
					return accessDeniedWithMsg("You don't have access to the model with the specified model ID.")
				}
				return empty403Err()
			})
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
		checks := modelChecks(context.Background(), models, "eu-central-1", caller, "111122223333", false,
			func(context.Context, string, string) error { return empty403Err() })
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
		err := a.apply(context.Background(), newPlan(), caller, "111122223333")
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
		err := a.apply(context.Background(), newPlan(), caller, "111122223333")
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
	err := a.apply(context.Background(), p, "", "111122223333")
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
