package pause

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/budgets"
	btypes "github.com/aws/aws-sdk-go-v2/service/budgets/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/SUSE/bedrock-toolkit/internal/par"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

const snapshotConcurrency = 5

// Snapshot records every user's limit and pause state at the end of a month. The monthly Lambda
// writes it before re-arming; usage reads it for past months.
type Snapshot struct {
	Month   string         `json:"month"`
	TakenAt time.Time      `json:"taken_at"`
	Account string         `json:"account"`
	ID      string         `json:"id"`
	Users   []SnapshotUser `json:"users"`
}

type SnapshotUser struct {
	Email          string    `json:"email"`
	Name           string    `json:"name"`
	Budget         string    `json:"budget"`
	Role           string    `json:"role"`
	Product        string    `json:"product,omitempty"`
	LimitUSD       float64   `json:"limit_usd"`
	PauseAtPercent int       `json:"pause_at_percent"`
	TriggerUSD     float64   `json:"trigger_usd"`
	State          State     `json:"state"`
	PausedAt       time.Time `json:"paused_at,omitzero"`
	By             string    `json:"paused_by,omitempty"`
	Reason         string    `json:"reason,omitempty"`
}

// DiscoveredUser is one user of the setup discovered from IAM roles + AWS Budgets, with the
// runtime metadata needed by Monthly, EnforceLimits, and fleet.Collect.
type DiscoveredUser struct {
	User           SnapshotUser
	Tags           map[string]string
	IAMUsers       []string
	SpendUSD       float64
	HasPauseNotify bool
	AlertAtPercent []int
	Notify         []string
	LegacyAction   *btypes.Action
}

// Find returns the entry for an email.
func (s *Snapshot) Find(email string) (SnapshotUser, bool) {
	for _, u := range s.Users {
		if strings.EqualFold(u.Email, email) {
			return u, true
		}
	}
	return SnapshotUser{}, false
}

// SnapshotKey is the S3 key of a month's snapshot.
func SnapshotKey(prefix, month string) string {
	return strings.Trim(prefix, "/") + "/" + month + ".json"
}

// PreviousMonth is the YYYY-MM before the month of t (UTC).
func PreviousMonth(t time.Time) string {
	t = t.UTC()
	return time.Date(t.Year(), t.Month()-1, 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
}

// MonthlyResult says what the monthly run did for each user.
type MonthlyResult struct {
	Snapshot Snapshot          `json:"snapshot"`
	Done     map[string]string `json:"done"`
	Errors   []string          `json:"errors,omitempty"`
}

type roleEntry struct {
	name     string
	iamUsers []string
}

func (m *Manager) userRoles(ctx context.Context) ([]roleEntry, error) {
	var out []roleEntry
	var marker *string
	for {
		r, err := m.IAM.ListRoles(ctx, &iam.ListRolesInput{
			PathPrefix: aws.String(policy.UserPath(m.ID)),
			Marker:     marker,
		})
		if err != nil {
			return nil, err
		}
		for _, role := range r.Roles {
			var iamUsers []string
			if u := policy.UserTrustIAMUser(policy.Decode(aws.ToString(role.AssumeRolePolicyDocument))); u != "" {
				iamUsers = []string{u}
			}
			out = append(out, roleEntry{name: aws.ToString(role.RoleName), iamUsers: iamUsers})
		}
		if !r.IsTruncated {
			break
		}
		marker = r.Marker
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

type budgetAmounts struct {
	limit float64
	spend float64
}

func (m *Manager) budgetInfo(ctx context.Context) (map[string]budgetAmounts, error) {
	out := map[string]budgetAmounts{}
	var token *string
	for {
		r, err := m.Budgets.DescribeBudgets(ctx, &budgets.DescribeBudgetsInput{AccountId: aws.String(m.Account), NextToken: token})
		if err != nil {
			return nil, err
		}
		for _, b := range r.Budgets {
			var ba budgetAmounts
			if b.BudgetLimit != nil {
				ba.limit, _ = strconv.ParseFloat(aws.ToString(b.BudgetLimit.Amount), 64)
			}
			if b.CalculatedSpend != nil && b.CalculatedSpend.ActualSpend != nil {
				ba.spend, _ = strconv.ParseFloat(aws.ToString(b.CalculatedSpend.ActualSpend.Amount), 64)
			}
			out[aws.ToString(b.BudgetName)] = ba
		}
		if r.NextToken == nil {
			return out, nil
		}
		token = r.NextToken
	}
}

// LegacyPauseActions lists any legacy Budget Actions belonging to m.ID.
func (m *Manager) LegacyPauseActions(ctx context.Context) ([]btypes.Action, error) {
	var out []btypes.Action
	var token *string
	for {
		r, err := m.Budgets.DescribeBudgetActionsForAccount(ctx, &budgets.DescribeBudgetActionsForAccountInput{
			AccountId: aws.String(m.Account), NextToken: token})
		if err != nil {
			return nil, err
		}
		for _, a := range r.Actions {
			if IsPauseAction(a, m.Account, m.ID) && strings.HasPrefix(aws.ToString(a.BudgetName), policy.BudgetName(m.ID, "")) {
				out = append(out, a)
			}
		}
		if r.NextToken == nil {
			break
		}
		token = r.NextToken
	}
	sort.Slice(out, func(i, j int) bool { return aws.ToString(out[i].BudgetName) < aws.ToString(out[j].BudgetName) })
	return out, nil
}

// TakeSnapshot reads the limit and pause state of every user of the id, discovering users via
// /bedrock-users/<id>/ IAM roles tagged bedrock-admin:id=<id> and AWS Budgets (without the 100
// ActionsPerAccount limit of DescribeBudgetActionsForAccount).
func (m *Manager) TakeSnapshot(ctx context.Context, month string) (Snapshot, []DiscoveredUser, error) {
	now := m.now().UTC()
	s := Snapshot{Month: month, TakenAt: now, Account: m.Account, ID: m.ID, Users: []SnapshotUser{}}
	roles, err := m.userRoles(ctx)
	if err != nil {
		return s, nil, fmt.Errorf("listing user roles: %w", err)
	}
	binfo, err := m.budgetInfo(ctx)
	if err != nil {
		return s, nil, fmt.Errorf("listing budgets: %w", err)
	}
	slots := make([]*DiscoveredUser, len(roles))
	err = par.Do(len(roles), snapshotConcurrency, func(i int) error {
		re := roles[i]
		t, err := m.RoleTags(ctx, re.name)
		if err != nil {
			if isNoSuchEntity(err) {
				return nil
			}
			return fmt.Errorf("reading tags of %s: %w", re.name, err)
		}
		if t[policy.IDTag] != m.ID {
			return nil
		}
		budget := policy.BudgetForRole(re.name)
		ba, hasBudget := binfo[budget]
		notifs, err := m.BudgetNotifications(ctx, budget)
		if err != nil {
			return fmt.Errorf("reading notifications of %s: %w", budget, err)
		}
		pct, hasSNS := notifs.PauseAtPercent, notifs.HasPauseNotify
		var legacy *btypes.Action
		if !hasSNS {
			if legacy, err = m.Action(ctx, budget); err != nil {
				return fmt.Errorf("reading legacy budget action of %s: %w", budget, err)
			}
		}
		if !hasBudget && !hasSNS && legacy == nil {
			return nil
		}
		actionStatus := ""
		actionID := ""
		iamUsers := re.iamUsers
		if legacy != nil {
			actionStatus, actionID = string(legacy.Status), aws.ToString(legacy.ActionId)
			if pct == 0 && legacy.ActionThreshold != nil {
				pct = int(legacy.ActionThreshold.ActionThresholdValue)
			}
			if len(iamUsers) == 0 && legacy.Definition != nil && legacy.Definition.IamActionDefinition != nil {
				iamUsers = legacy.Definition.IamActionDefinition.Users
			}
		}
		st := DeriveAt(actionStatus, t, hasSNS, now)
		if st.State == Paused && st.PausedAt.IsZero() && actionID != "" {
			st.PausedAt = m.lastExecution(ctx, budget, actionID)
		}
		su := SnapshotUser{
			Email:          t[policy.OwnerTag],
			Name:           strings.TrimPrefix(budget, policy.BudgetName(m.ID, "")),
			Budget:         budget,
			Role:           re.name,
			Product:        t[policy.ProductTag],
			LimitUSD:       ba.limit,
			PauseAtPercent: pct,
			TriggerUSD:     float64(int64(ba.limit*float64(pct)+0.5)) / 100,
			State:          st.State,
			PausedAt:       st.PausedAt,
			By:             st.By,
			Reason:         st.Reason,
		}
		slots[i] = &DiscoveredUser{
			User:           su,
			Tags:           t,
			IAMUsers:       iamUsers,
			SpendUSD:       ba.spend,
			HasPauseNotify: hasSNS,
			AlertAtPercent: notifs.AlertAtPercent,
			Notify:         notifs.Notify,
			LegacyAction:   legacy,
		}
		return nil
	})
	if err != nil {
		return s, nil, err
	}
	var discovered []DiscoveredUser
	for _, du := range slots {
		if du != nil {
			discovered = append(discovered, *du)
		}
	}
	sort.Slice(discovered, func(i, j int) bool { return discovered[i].User.Budget < discovered[j].User.Budget })
	for _, du := range discovered {
		s.Users = append(s.Users, du.User)
	}
	return s, discovered, nil
}

// Monthly runs on the 1st: saves the snapshot of the month that ended (via save), then re-arms every
// user that is budget-paused or off for the month (clearing bedrock:budget-paused-at and
// bedrock:unpaused-for-month, detaching bedrock-deny-<id>, and reversing/resetting any legacy
// Budget Actions), while keeping pauses by hand in place. Errors for one user do not stop the
// others; a failed snapshot does not stop the re-arming (nobody stays locked out because S3 failed),
// but makes the run fail.
func (m *Manager) Monthly(ctx context.Context, save func(context.Context, Snapshot) error) (MonthlyResult, error) {
	res := MonthlyResult{Done: map[string]string{}}
	snap, discovered, err := m.TakeSnapshot(ctx, PreviousMonth(m.now()))
	if err != nil {
		return res, err
	}
	res.Snapshot = snap
	if err := save(ctx, snap); err != nil {
		res.Errors = append(res.Errors, "saving the snapshot: "+err.Error())
	}
	var mu sync.Mutex
	_ = par.Do(len(discovered), snapshotConcurrency, func(i int) error {
		du := discovered[i]
		budget, role := du.User.Budget, du.User.Role
		_, manual := du.Tags[TagPausedBy]
		var status string
		var userErrs []string

		if du.LegacyAction != nil {
			id := aws.ToString(du.LegacyAction.ActionId)
			var err error
			switch du.LegacyAction.Status {
			case btypes.ActionStatusExecutionSuccess:
				if err = m.ReverseAndWait(ctx, budget, id); err == nil {
					err = m.Reset(ctx, budget, id)
				}
				status = "re-armed (was paused)"
			case btypes.ActionStatusReverseSuccess:
				err = m.Reset(ctx, budget, id)
				status = "re-armed (was off)"
			default:
				status = "unchanged (" + string(du.LegacyAction.Status) + ")"
			}
			if err != nil {
				status = "failed"
				userErrs = append(userErrs, err.Error())
			}
		}

		// Clear tag-based budget pause state.
		var untag []string
		if du.Tags[TagBudgetPausedAt] != "" {
			if !manual {
				if _, err := m.IAM.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String(role),
					PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID))}); err != nil && !isNoSuchEntity(err) {
					userErrs = append(userErrs, fmt.Sprintf("detaching %s from %s: %v", policy.DenyPolicyName(m.ID), role, err))
				} else if err := m.DetachFromUsers(ctx, du.IAMUsers); err != nil {
					userErrs = append(userErrs, err.Error())
				}
			}
			untag = append(untag, TagBudgetPausedAt)
			if status == "" {
				status = "re-armed (was paused)"
			}
		}
		if du.Tags[TagUnpausedForMonth] != "" {
			untag = append(untag, TagUnpausedForMonth)
			if status == "" {
				status = "re-armed (was off)"
			}
		}
		if len(untag) > 0 && len(userErrs) == 0 {
			if _, err := m.IAM.UntagRole(ctx, &iam.UntagRoleInput{RoleName: aws.String(role), TagKeys: untag}); err != nil {
				userErrs = append(userErrs, fmt.Sprintf("untagging %s: %v", role, err))
			}
		}
		if status == "" {
			status = "unchanged (" + string(du.User.State) + ")"
		}
		if len(userErrs) > 0 {
			status = "failed"
		}

		if manual {
			// Ensure bedrock-deny stays attached for manual pauses (a legacy ReverseBudgetAction
			// detaches bedrock-deny even from manually paused roles/users).
			if _, err := m.IAM.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{RoleName: aws.String(role),
				PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID))}); err != nil {
				userErrs = append(userErrs, fmt.Sprintf("keeping the pause by hand of %s: %v", role, err))
			} else if err := m.AttachToUsers(ctx, du.IAMUsers); err != nil {
				userErrs = append(userErrs, fmt.Sprintf("keeping the pause by hand of %s: %v", role, err))
			} else {
				status += "; still paused by hand"
			}
		}

		mu.Lock()
		res.Done[budget] = status
		res.Errors = append(res.Errors, userErrs...)
		mu.Unlock()
		return nil
	})
	if len(res.Errors) > 0 {
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	return res, nil
}

// ParseSnapshot decodes a snapshot file.
func ParseSnapshot(b []byte) (*Snapshot, error) {
	var s Snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("reading snapshot: %w", err)
	}
	return &s, nil
}
