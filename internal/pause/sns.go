package pause

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/budgets"
	btypes "github.com/aws/aws-sdk-go-v2/service/budgets/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/SUSE/bedrock-toolkit/internal/par"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// ParseBudgetName extracts a budget name belonging to setup id (prefix bedrock-<id>-) from an AWS
// Budgets SNS notification's subject or message body. Returns "" if none matches.
func ParseBudgetName(subject, message, id string) string {
	prefix := policy.BudgetName(id, "")
	for _, line := range strings.Split(message, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) > len("budget name:") && strings.EqualFold(trimmed[:len("budget name:")], "budget name:") {
			name := strings.TrimSpace(trimmed[len("budget name:"):])
			if fields := strings.Fields(name); len(fields) > 0 {
				name = fields[0]
			}
			if strings.HasPrefix(name, prefix) && len(name) > len(prefix) {
				return name
			}
		}
	}
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(prefix) + `[a-z0-9][a-z0-9-]*\b`)
	if m := re.FindString(subject); m != "" {
		return m
	}
	return re.FindString(message)
}

// CheckResult describes what CheckAndPause decided for one budget.
type CheckResult struct {
	Budget     string  `json:"budget"`
	Action     string  `json:"action"`
	SpendUSD   float64 `json:"spend_usd,omitempty"`
	TriggerUSD float64 `json:"trigger_usd,omitempty"`
}

// CheckAndPause handles one AWS Budgets SNS notification for budgetName. It verifies the budget
// belongs to m.ID, checks that pause is not turned off for the current UTC month, re-verifies live
// spend and limit via budgets:DescribeBudget against the budget's SNS pause threshold, and
// idempotently attaches bedrock-deny-<id> to the personal role and managed IAM users.
func (m *Manager) CheckAndPause(ctx context.Context, budgetName string) (CheckResult, error) {
	res := CheckResult{Budget: budgetName}
	prefix := policy.BudgetName(m.ID, "")
	if !strings.HasPrefix(budgetName, prefix) || len(budgetName) <= len(prefix) {
		res.Action = "ignored-foreign-budget"
		return res, nil
	}
	role := policy.RoleForBudget(budgetName)
	r, err := m.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(role)})
	if err != nil {
		if isNoSuchEntity(err) {
			res.Action = "skipped-role-missing"
			return res, nil
		}
		return res, fmt.Errorf("reading role %s: %w", role, err)
	}
	tags, err := m.RoleTags(ctx, role)
	if err != nil {
		return res, fmt.Errorf("reading tags of %s: %w", role, err)
	}
	if tags[policy.IDTag] != m.ID {
		res.Action = "ignored-foreign-role"
		return res, nil
	}
	now := m.now().UTC()
	if tags[TagUnpausedForMonth] == now.Format("2006-01") {
		res.Action = "skipped-off-for-month"
		return res, nil
	}

	var iamUsers []string
	if r.Role != nil {
		if u := policy.UserTrustIAMUser(policy.Decode(aws.ToString(r.Role.AssumeRolePolicyDocument))); u != "" {
			iamUsers = []string{u}
		}
	}

	b, err := m.Budgets.DescribeBudget(ctx, &budgets.DescribeBudgetInput{
		AccountId:  aws.String(m.Account),
		BudgetName: aws.String(budgetName),
	})
	if err != nil {
		var nf *btypes.NotFoundException
		if errors.As(err, &nf) {
			res.Action = "skipped-budget-missing"
			return res, nil
		}
		return res, fmt.Errorf("reading budget %s: %w", budgetName, err)
	}
	var limit, spend float64
	if b.Budget != nil {
		if b.Budget.BudgetLimit != nil {
			limit, _ = strconv.ParseFloat(aws.ToString(b.Budget.BudgetLimit.Amount), 64)
		}
		if b.Budget.CalculatedSpend != nil && b.Budget.CalculatedSpend.ActualSpend != nil {
			spend, _ = strconv.ParseFloat(aws.ToString(b.Budget.CalculatedSpend.ActualSpend.Amount), 64)
		}
	}
	pct, hasSNS, err := m.PauseThreshold(ctx, budgetName)
	if err != nil {
		return res, fmt.Errorf("reading pause threshold of %s: %w", budgetName, err)
	}
	if !hasSNS || limit <= 0 || pct <= 0 {
		res.Action = "skipped-no-pause-threshold"
		return res, nil
	}
	trigger := float64(int64(limit*float64(pct)+0.5)) / 100
	res.SpendUSD, res.TriggerUSD = spend, trigger
	if spend < trigger {
		res.Action = "skipped-under-limit"
		return res, nil
	}

	if tags[TagBudgetPausedAt] != "" {
		// Already budget-paused: ensure deny policy is still attached without overwriting timestamp.
		if _, err := m.IAM.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
			RoleName:  aws.String(role),
			PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID)),
		}); err != nil {
			return res, fmt.Errorf("attaching %s to %s: %w", policy.DenyPolicyName(m.ID), role, err)
		}
		if err := m.AttachToUsers(ctx, iamUsers); err != nil {
			return res, err
		}
		res.Action = "already-paused"
		return res, nil
	}

	if err := m.BudgetPause(ctx, role, iamUsers, now); err != nil {
		return res, err
	}
	res.Action = "paused"
	return res, nil
}

// EnforceResult reports what the daily safety-net check paused.
type EnforceResult struct {
	Paused []string `json:"paused,omitempty"`
	Errors []string `json:"errors,omitempty"`
}

// EnforceDiscovered checks every armed user in discovered whose live budget spend has reached or
// exceeded their trigger, and pauses them idempotently. Users who are already paused, paused by
// hand, or unpaused for the current UTC month (state == Off) are skipped.
func (m *Manager) EnforceDiscovered(ctx context.Context, discovered []DiscoveredUser) (EnforceResult, error) {
	var res EnforceResult
	var mu sync.Mutex
	now := m.now().UTC()
	_ = par.Do(len(discovered), snapshotConcurrency, func(i int) error {
		du := discovered[i]
		if !du.HasPauseNotify || du.User.State != Armed {
			return nil
		}
		if du.User.LimitUSD <= 0 || du.User.PauseAtPercent <= 0 || du.SpendUSD < du.User.TriggerUSD {
			return nil
		}
		if err := m.BudgetPause(ctx, du.User.Role, du.IAMUsers, now); err != nil {
			mu.Lock()
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", du.User.Budget, err))
			mu.Unlock()
			return nil
		}
		mu.Lock()
		res.Paused = append(res.Paused, du.User.Budget)
		mu.Unlock()
		return nil
	})
	if len(res.Errors) > 0 {
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	return res, nil
}
