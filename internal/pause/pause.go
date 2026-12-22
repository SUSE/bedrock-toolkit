// Package pause holds the pause state model and the operations that change it. The CLI and the
// monthly Lambda share it.
package pause

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/budgets"
	btypes "github.com/aws/aws-sdk-go-v2/service/budgets/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	itypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// Tags on a personal role that record runtime actions.
const (
	TagPausedBy         = "bedrock:paused-by"
	TagPausedAt         = "bedrock:paused-at"
	TagPauseReason      = "bedrock:pause-reason"
	TagUnpausedBy       = "bedrock:unpaused-by"
	TagUnpausedAt       = "bedrock:unpaused-at"
	TagUnpauseReason    = "bedrock:unpause-reason"
	TagBudgetPausedAt   = "bedrock:budget-paused-at"
	TagUnpausedForMonth = "bedrock:unpaused-for-month"
)

type State string

const (
	Armed        State = "armed"
	Paused       State = "paused"
	PausedByHand State = "paused-by-hand"
	Off          State = "off"
	Busy         State = "in-progress"
	Failed       State = "failed"
	NoAction     State = "no-action"
)

// Status is a user's pause state, derived from the budget action and the role's tags.
type Status struct {
	State        State     `json:"state"`
	ActionStatus string    `json:"action_status,omitempty"`
	ActionID     string    `json:"action_id,omitempty"`
	PausedAt     time.Time `json:"paused_at,omitzero"`
	By           string    `json:"paused_by,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	// Underlying is the action's state for a user paused by hand.
	Underlying State `json:"underlying,omitempty"`
}

// FromAction maps a budget action status to a state.
func FromAction(status string) State {
	switch btypes.ActionStatus(status) {
	case btypes.ActionStatusStandby, btypes.ActionStatusPending:
		return Armed
	case btypes.ActionStatusExecutionSuccess:
		return Paused
	case btypes.ActionStatusReverseSuccess:
		return Off
	case btypes.ActionStatusExecutionInProgress, btypes.ActionStatusReverseInProgress, btypes.ActionStatusResetInProgress:
		return Busy
	case btypes.ActionStatusExecutionFailure, btypes.ActionStatusReverseFailure, btypes.ActionStatusResetFailure:
		return Failed
	case "":
		return NoAction
	}
	return Failed
}

// Derive combines a legacy action status and the role tags. A pause by hand wins over the budget
// pause state.
func Derive(actionStatus string, tags map[string]string) Status {
	return DeriveAt(actionStatus, tags, false, time.Now())
}

// DeriveAt combines tag-based budget pause state, an optional legacy Budget Action status, whether
// SNS pause notifications are configured, and manual pause tags at now. Manual pause tags always
// win over budget pause state.
func DeriveAt(actionStatus string, tags map[string]string, hasPauseNotify bool, now time.Time) Status {
	var s Status
	s.ActionStatus = actionStatus
	switch {
	case tags[TagBudgetPausedAt] != "":
		s.State = Paused
		if t, err := time.Parse(time.RFC3339, tags[TagBudgetPausedAt]); err == nil {
			s.PausedAt = t
		}
	case tags[TagUnpausedForMonth] != "" && tags[TagUnpausedForMonth] == now.UTC().Format("2006-01"):
		s.State = Off
	case actionStatus != "":
		s.State = FromAction(actionStatus)
	case hasPauseNotify:
		s.State = Armed
	default:
		s.State = NoAction
	}
	if by, ok := tags[TagPausedBy]; ok {
		s.Underlying = s.State
		s.State = PausedByHand
		s.By = by
		s.Reason = tags[TagPauseReason]
		if t, err := time.Parse(time.RFC3339, tags[TagPausedAt]); err == nil {
			s.PausedAt = t
		}
	}
	return s
}

// NextMonth is the 1st of the month after t, in UTC.
func NextMonth(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

// Text renders a state the way usage and plan show it.
func (s Status) Text(now time.Time) string {
	switch s.State {
	case Armed:
		return "armed"
	case Paused:
		if s.PausedAt.IsZero() {
			return "PAUSED"
		}
		return "PAUSED (" + s.PausedAt.UTC().Format("Jan 2") + ")"
	case PausedByHand:
		var parts []string
		if !s.PausedAt.IsZero() {
			parts = append(parts, s.PausedAt.UTC().Format("Jan 2"))
		}
		if s.Reason != "" {
			parts = append(parts, s.Reason)
		}
		if len(parts) == 0 {
			return "PAUSED by hand"
		}
		return "PAUSED by hand (" + strings.Join(parts, ": ") + ")"
	case Off:
		return "off until " + NextMonth(now).Format("Jan 2")
	case Busy:
		return "changing (" + s.ActionStatus + ")"
	case Failed:
		return "ERROR (" + s.ActionStatus + ")"
	case NoAction:
		return "no pause action"
	}
	return string(s.State)
}

// BudgetsAPI is the part of the AWS Budgets client this package uses.
type BudgetsAPI interface {
	DescribeBudget(context.Context, *budgets.DescribeBudgetInput, ...func(*budgets.Options)) (*budgets.DescribeBudgetOutput, error)
	DescribeBudgets(context.Context, *budgets.DescribeBudgetsInput, ...func(*budgets.Options)) (*budgets.DescribeBudgetsOutput, error)
	DescribeNotificationsForBudget(context.Context, *budgets.DescribeNotificationsForBudgetInput, ...func(*budgets.Options)) (*budgets.DescribeNotificationsForBudgetOutput, error)
	DescribeSubscribersForNotification(context.Context, *budgets.DescribeSubscribersForNotificationInput, ...func(*budgets.Options)) (*budgets.DescribeSubscribersForNotificationOutput, error)
	// Legacy Budget Actions APIs retained for migrating unmigrated users cleanly.
	DescribeBudgetAction(context.Context, *budgets.DescribeBudgetActionInput, ...func(*budgets.Options)) (*budgets.DescribeBudgetActionOutput, error)
	ExecuteBudgetAction(context.Context, *budgets.ExecuteBudgetActionInput, ...func(*budgets.Options)) (*budgets.ExecuteBudgetActionOutput, error)
	DescribeBudgetActionsForBudget(context.Context, *budgets.DescribeBudgetActionsForBudgetInput, ...func(*budgets.Options)) (*budgets.DescribeBudgetActionsForBudgetOutput, error)
	DescribeBudgetActionsForAccount(context.Context, *budgets.DescribeBudgetActionsForAccountInput, ...func(*budgets.Options)) (*budgets.DescribeBudgetActionsForAccountOutput, error)
	DescribeBudgetActionHistories(context.Context, *budgets.DescribeBudgetActionHistoriesInput, ...func(*budgets.Options)) (*budgets.DescribeBudgetActionHistoriesOutput, error)
}

// IAMAPI is the part of the IAM client this package uses.
type IAMAPI interface {
	ListRoles(context.Context, *iam.ListRolesInput, ...func(*iam.Options)) (*iam.ListRolesOutput, error)
	GetRole(context.Context, *iam.GetRoleInput, ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	ListRoleTags(context.Context, *iam.ListRoleTagsInput, ...func(*iam.Options)) (*iam.ListRoleTagsOutput, error)
	TagRole(context.Context, *iam.TagRoleInput, ...func(*iam.Options)) (*iam.TagRoleOutput, error)
	UntagRole(context.Context, *iam.UntagRoleInput, ...func(*iam.Options)) (*iam.UntagRoleOutput, error)
	AttachRolePolicy(context.Context, *iam.AttachRolePolicyInput, ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error)
	DetachRolePolicy(context.Context, *iam.DetachRolePolicyInput, ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error)
	AttachUserPolicy(context.Context, *iam.AttachUserPolicyInput, ...func(*iam.Options)) (*iam.AttachUserPolicyOutput, error)
	DetachUserPolicy(context.Context, *iam.DetachUserPolicyInput, ...func(*iam.Options)) (*iam.DetachUserPolicyOutput, error)
}

// Manager changes pause state.
type Manager struct {
	Budgets BudgetsAPI
	IAM     IAMAPI
	Account string
	// ID is the account setup's id: the Manager only acts on its deny policy and personal roles.
	ID string
	// Poll and Wait control how long a reverse or reset is waited for.
	Poll  time.Duration
	Wait  time.Duration
	Now   func() time.Time
	Sleep func(time.Duration)
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) sleep(d time.Duration) {
	if m.Sleep != nil {
		m.Sleep(d)
		return
	}
	time.Sleep(d)
}

// RoleTags returns a role's tags as a map.
func (m *Manager) RoleTags(ctx context.Context, role string) (map[string]string, error) {
	out := map[string]string{}
	var marker *string
	for {
		r, err := m.IAM.ListRoleTags(ctx, &iam.ListRoleTagsInput{RoleName: aws.String(role), Marker: marker})
		if err != nil {
			return nil, err
		}
		for _, t := range r.Tags {
			out[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		if !r.IsTruncated {
			return out, nil
		}
		marker = r.Marker
	}
}

// Action returns the budget's pause action (the one that attaches bedrock-deny), or nil.
func (m *Manager) Action(ctx context.Context, budget string) (*btypes.Action, error) {
	r, err := m.Budgets.DescribeBudgetActionsForBudget(ctx, &budgets.DescribeBudgetActionsForBudgetInput{
		AccountId: aws.String(m.Account), BudgetName: aws.String(budget)})
	if err != nil {
		var nf *btypes.NotFoundException
		if errors.As(err, &nf) {
			return nil, nil
		}
		return nil, err
	}
	for i := range r.Actions {
		if IsPauseAction(r.Actions[i], m.Account, m.ID) {
			return &r.Actions[i], nil
		}
	}
	return nil, nil
}

// IsPauseAction reports whether an action attaches the id's deny policy.
func IsPauseAction(a btypes.Action, account, id string) bool {
	return a.ActionType == btypes.ActionTypeIam && a.Definition != nil && a.Definition.IamActionDefinition != nil &&
		aws.ToString(a.Definition.IamActionDefinition.PolicyArn) == policy.DenyPolicyArn(account, id)
}

// IsPauseTopicArn reports whether arn is this setup's pause SNS topic in account (in any region).
func IsPauseTopicArn(arn, account, id string) bool {
	parts := strings.Split(arn, ":")
	return len(parts) == 6 && parts[0] == "arn" && parts[1] == "aws" && parts[2] == "sns" &&
		parts[3] != "" && parts[4] == account && parts[5] == policy.PauseTopicName(id)
}

// BudgetAlerts summarizes the pause and alert notifications configured on one budget.
type BudgetAlerts struct {
	PauseAtPercent int
	HasPauseNotify bool
	AlertAtPercent []int
	Notify         []string
}

// BudgetNotifications reads the pause threshold, email alert thresholds, and email notification
// recipients of budget in a single pass over its notifications.
func (m *Manager) BudgetNotifications(ctx context.Context, budget string) (BudgetAlerts, error) {
	var out BudgetAlerts
	alertSet := map[int]bool{}
	notifySet := map[string]bool{}
	var token *string
	for {
		nr, err := m.Budgets.DescribeNotificationsForBudget(ctx, &budgets.DescribeNotificationsForBudgetInput{
			AccountId: aws.String(m.Account), BudgetName: aws.String(budget), NextToken: token})
		if err != nil {
			var nf *btypes.NotFoundException
			if errors.As(err, &nf) {
				return out, nil
			}
			return out, err
		}
		for _, n := range nr.Notifications {
			if n.NotificationType != btypes.NotificationTypeActual ||
				n.ComparisonOperator != btypes.ComparisonOperatorGreaterThan ||
				// AWS omits ThresholdType when it is the default, PERCENTAGE.
				(n.ThresholdType != btypes.ThresholdTypePercentage && n.ThresholdType != "") {
				continue
			}
			pct := int(math.Round(n.Threshold))
			hasEmail := false
			var stoken *string
			for {
				sr, err := m.Budgets.DescribeSubscribersForNotification(ctx, &budgets.DescribeSubscribersForNotificationInput{
					AccountId: aws.String(m.Account), BudgetName: aws.String(budget),
					Notification: &n, NextToken: stoken})
				if err != nil {
					return out, err
				}
				for _, s := range sr.Subscribers {
					addr := aws.ToString(s.Address)
					if s.SubscriptionType == btypes.SubscriptionTypeSns && IsPauseTopicArn(addr, m.Account, m.ID) {
						if !out.HasPauseNotify {
							out.PauseAtPercent = pct
							out.HasPauseNotify = true
						}
						continue
					}
					if s.SubscriptionType == btypes.SubscriptionTypeEmail && addr != "" {
						hasEmail = true
						notifySet[addr] = true
					}
				}
				if sr.NextToken == nil {
					break
				}
				stoken = sr.NextToken
			}
			if hasEmail {
				alertSet[pct] = true
			}
		}
		if nr.NextToken == nil {
			break
		}
		token = nr.NextToken
	}
	for p := range alertSet {
		out.AlertAtPercent = append(out.AlertAtPercent, p)
	}
	sort.Ints(out.AlertAtPercent)
	for addr := range notifySet {
		out.Notify = append(out.Notify, addr)
	}
	sort.Strings(out.Notify)
	return out, nil
}

// PauseThreshold returns the pause_at_percent threshold of the budget's SNS pause notification,
// and whether such a notification exists.
func (m *Manager) PauseThreshold(ctx context.Context, budget string) (int, bool, error) {
	ba, err := m.BudgetNotifications(ctx, budget)
	return ba.PauseAtPercent, ba.HasPauseNotify, err
}

// Status reads a user's current pause state, preferring SNS pause notifications and tag-based state
// and falling back to any legacy Budget Action during migration.
func (m *Manager) Status(ctx context.Context, role, budget string) (Status, error) {
	_, hasSNS, err := m.PauseThreshold(ctx, budget)
	if err != nil {
		return Status{}, err
	}
	var a *btypes.Action
	if !hasSNS {
		if a, err = m.Action(ctx, budget); err != nil {
			return Status{}, err
		}
	}
	return m.StatusForNotify(ctx, role, budget, hasSNS, a)
}

// StatusFor is Status for a caller that already read a legacy Budget Action (nil for none).
func (m *Manager) StatusFor(ctx context.Context, role, budget string, a *btypes.Action) (Status, error) {
	return m.StatusForNotify(ctx, role, budget, false, a)
}

// StatusForNotify is Status for a caller that already observed the budget's SNS pause notification
// and/or legacy Budget Action.
func (m *Manager) StatusForNotify(ctx context.Context, role, budget string, hasPauseNotify bool, a *btypes.Action) (Status, error) {
	tags, err := m.RoleTags(ctx, role)
	if err != nil {
		return Status{}, err
	}
	st := ""
	id := ""
	if a != nil {
		st, id = string(a.Status), aws.ToString(a.ActionId)
	}
	s := DeriveAt(st, tags, hasPauseNotify, m.now())
	s.ActionID = id
	if s.State == Paused && s.PausedAt.IsZero() && id != "" {
		s.PausedAt = m.lastExecution(ctx, budget, id)
	}
	return s, nil
}

// lastExecution finds when the action last paused the user; zero if unknown.
func (m *Manager) lastExecution(ctx context.Context, budget, id string) time.Time {
	r, err := m.Budgets.DescribeBudgetActionHistories(ctx, &budgets.DescribeBudgetActionHistoriesInput{
		AccountId: aws.String(m.Account), BudgetName: aws.String(budget), ActionId: aws.String(id)})
	if err != nil {
		return time.Time{}
	}
	var last time.Time
	for _, h := range r.ActionHistories {
		if h.Status == btypes.ActionStatusExecutionSuccess && h.Timestamp != nil && h.Timestamp.After(last) {
			last = *h.Timestamp
		}
	}
	return last
}

var tagUnsafe = regexp.MustCompile(`[^\p{L}\p{Z}\p{N}_.:/=+\-@]+`)

// TagValue makes text safe for an IAM tag value (256 characters, limited character set).
func TagValue(s string) string {
	s = strings.TrimSpace(tagUnsafe.ReplaceAllString(s, " "))
	if len(s) > 256 {
		s = s[:256]
	}
	return s
}

// Pause pauses a user by hand: attaches bedrock-deny to the role and the user's IAM users, and
// records who, when and why on the role.
func (m *Manager) Pause(ctx context.Context, role string, iamUsers []string, by, reason string) error {
	if _, err := m.IAM.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{RoleName: aws.String(role),
		PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID))}); err != nil {
		return fmt.Errorf("attaching %s to %s: %w", policy.DenyPolicyName(m.ID), role, err)
	}
	if err := m.AttachToUsers(ctx, iamUsers); err != nil {
		return err
	}
	_, err := m.IAM.TagRole(ctx, &iam.TagRoleInput{RoleName: aws.String(role), Tags: []itypes.Tag{
		{Key: aws.String(TagPausedBy), Value: aws.String(TagValue(by))},
		{Key: aws.String(TagPausedAt), Value: aws.String(m.now().UTC().Format(time.RFC3339))},
		{Key: aws.String(TagPauseReason), Value: aws.String(TagValue(reason))},
	}})
	return err
}

// BudgetPause pauses a user for exceeding their budget threshold: attaches bedrock-deny to the
// role and the user's IAM users and stamps bedrock:budget-paused-at on the role. Idempotent.
func (m *Manager) BudgetPause(ctx context.Context, role string, iamUsers []string, at time.Time) error {
	if _, err := m.IAM.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{RoleName: aws.String(role),
		PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID))}); err != nil {
		return fmt.Errorf("attaching %s to %s: %w", policy.DenyPolicyName(m.ID), role, err)
	}
	if err := m.AttachToUsers(ctx, iamUsers); err != nil {
		return err
	}
	if at.IsZero() {
		at = m.now()
	}
	_, err := m.IAM.TagRole(ctx, &iam.TagRoleInput{RoleName: aws.String(role), Tags: []itypes.Tag{
		{Key: aws.String(TagBudgetPausedAt), Value: aws.String(at.UTC().Format(time.RFC3339))},
	}})
	return err
}

// RoleIAMUsers returns the managed IAM user name(s) allowed by role's trust policy.
func (m *Manager) RoleIAMUsers(ctx context.Context, role string) ([]string, error) {
	r, err := m.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(role)})
	if err != nil {
		if isNoSuchEntity(err) {
			return nil, nil
		}
		return nil, err
	}
	if r.Role == nil {
		return nil, nil
	}
	if u := policy.UserTrustIAMUser(policy.Decode(aws.ToString(r.Role.AssumeRolePolicyDocument))); u != "" {
		return []string{u}, nil
	}
	return nil, nil
}

// ActionUsers returns the IAM users associated with a user's personal role, reading the role's
// trust policy and falling back to any legacy Budget Action.
func (m *Manager) ActionUsers(ctx context.Context, budget string) ([]string, error) {
	if us, err := m.RoleIAMUsers(ctx, policy.RoleForBudget(budget)); err != nil {
		return nil, err
	} else if len(us) > 0 {
		return us, nil
	}
	a, err := m.Action(ctx, budget)
	if err != nil || a == nil || a.Definition == nil || a.Definition.IamActionDefinition == nil {
		return nil, err
	}
	return a.Definition.IamActionDefinition.Users, nil
}

// AttachToUsers attaches bedrock-deny to IAM users.
func (m *Manager) AttachToUsers(ctx context.Context, iamUsers []string) error {
	for _, u := range iamUsers {
		if _, err := m.IAM.AttachUserPolicy(ctx, &iam.AttachUserPolicyInput{UserName: aws.String(u),
			PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID))}); err != nil {
			return fmt.Errorf("attaching %s to IAM user %s: %w", policy.DenyPolicyName(m.ID), u, err)
		}
	}
	return nil
}

// DetachFromUsers detaches bedrock-deny from IAM users; a user without it is fine.
func (m *Manager) DetachFromUsers(ctx context.Context, iamUsers []string) error {
	for _, u := range iamUsers {
		if _, err := m.IAM.DetachUserPolicy(ctx, &iam.DetachUserPolicyInput{UserName: aws.String(u),
			PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID))}); err != nil && !isNoSuchEntity(err) {
			return fmt.Errorf("detaching %s from IAM user %s: %w", policy.DenyPolicyName(m.ID), u, err)
		}
	}
	return nil
}

// Result says what an unpause did.
type Result string

const (
	NotPaused        Result = "not-paused"
	RemovedManual    Result = "removed-manual-pause"
	TurnedOff        Result = "off-until-1st"
	Rearmed          Result = "rearmed"
	StillPausedByAWS Result = "removed-manual-still-over-limit"
)

// Unpause restores access. A pause by hand is removed (the action is left as it is); a pause by
// AWS Budgets is reversed, which leaves the pause off until the 1st. iamUsers are the user's IAM
// users, paused with the role.
func (m *Manager) Unpause(ctx context.Context, role, budget string, iamUsers []string, by, reason string) (Result, error) {
	s, err := m.Status(ctx, role, budget)
	if err != nil {
		return "", err
	}
	switch s.State {
	case PausedByHand:
		if s.Underlying != Paused {
			if _, err := m.IAM.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String(role),
				PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID))}); err != nil && !isNoSuchEntity(err) {
				return "", fmt.Errorf("detaching %s from %s: %w", policy.DenyPolicyName(m.ID), role, err)
			}
			if err := m.DetachFromUsers(ctx, iamUsers); err != nil {
				return "", err
			}
		}
		if _, err := m.IAM.UntagRole(ctx, &iam.UntagRoleInput{RoleName: aws.String(role),
			TagKeys: []string{TagPausedBy, TagPausedAt, TagPauseReason}}); err != nil {
			return "", err
		}
		if err := m.record(ctx, role, by, reason); err != nil {
			return "", err
		}
		if s.Underlying == Paused {
			return StillPausedByAWS, nil
		}
		return RemovedManual, nil
	case Paused:
		if s.ActionID != "" && btypes.ActionStatus(s.ActionStatus) == btypes.ActionStatusExecutionSuccess {
			if err := m.ReverseAndWait(ctx, budget, s.ActionID); err != nil {
				return "", err
			}
			// Also clear any budget-paused-at tag if present during migration.
			if _, err := m.IAM.UntagRole(ctx, &iam.UntagRoleInput{RoleName: aws.String(role),
				TagKeys: []string{TagBudgetPausedAt}}); err != nil {
				return "", err
			}
			return TurnedOff, m.record(ctx, role, by, reason)
		}
		if _, err := m.IAM.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String(role),
			PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID))}); err != nil && !isNoSuchEntity(err) {
			return "", fmt.Errorf("detaching %s from %s: %w", policy.DenyPolicyName(m.ID), role, err)
		}
		if err := m.DetachFromUsers(ctx, iamUsers); err != nil {
			return "", err
		}
		if _, err := m.IAM.UntagRole(ctx, &iam.UntagRoleInput{RoleName: aws.String(role),
			TagKeys: []string{TagBudgetPausedAt}}); err != nil {
			return "", err
		}
		if _, err := m.IAM.TagRole(ctx, &iam.TagRoleInput{RoleName: aws.String(role), Tags: []itypes.Tag{
			{Key: aws.String(TagUnpausedForMonth), Value: aws.String(m.now().UTC().Format("2006-01"))},
		}}); err != nil {
			return "", err
		}
		return TurnedOff, m.record(ctx, role, by, reason)
	case Busy, Failed, NoAction:
		return "", fmt.Errorf("pause state is %s; run bedrock-admin apply or check the role", s.Text(m.now()))
	}
	return NotPaused, nil
}

// UnpauseAndRearm reverses a budget pause (tag-based or legacy Budget Action) and leaves the user
// armed at the budget's current threshold. apply uses it when a raised limit puts the trigger above
// spend.
func (m *Manager) UnpauseAndRearm(ctx context.Context, role, budget, actionID string, iamUsers []string, by, reason string) error {
	if actionID != "" {
		if err := m.ReverseAndWait(ctx, budget, actionID); err != nil {
			return err
		}
		if err := m.Reset(ctx, budget, actionID); err != nil {
			return err
		}
	} else {
		if _, err := m.IAM.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String(role),
			PolicyArn: aws.String(policy.DenyPolicyArn(m.Account, m.ID))}); err != nil && !isNoSuchEntity(err) {
			return fmt.Errorf("detaching %s from %s: %w", policy.DenyPolicyName(m.ID), role, err)
		}
		if err := m.DetachFromUsers(ctx, iamUsers); err != nil {
			return err
		}
	}
	if _, err := m.IAM.UntagRole(ctx, &iam.UntagRoleInput{RoleName: aws.String(role),
		TagKeys: []string{TagBudgetPausedAt, TagUnpausedForMonth}}); err != nil {
		return err
	}
	return m.record(ctx, role, by, reason)
}

func (m *Manager) record(ctx context.Context, role, by, reason string) error {
	if reason == "" {
		reason = "-"
	}
	_, err := m.IAM.TagRole(ctx, &iam.TagRoleInput{RoleName: aws.String(role), Tags: []itypes.Tag{
		{Key: aws.String(TagUnpausedBy), Value: aws.String(TagValue(by))},
		{Key: aws.String(TagUnpausedAt), Value: aws.String(m.now().UTC().Format(time.RFC3339))},
		{Key: aws.String(TagUnpauseReason), Value: aws.String(TagValue(reason))},
	}})
	return err
}

func (m *Manager) actionStatus(ctx context.Context, budget, id string) (btypes.ActionStatus, error) {
	r, err := m.Budgets.DescribeBudgetAction(ctx, &budgets.DescribeBudgetActionInput{
		AccountId: aws.String(m.Account), BudgetName: aws.String(budget), ActionId: aws.String(id)})
	if err != nil {
		return "", err
	}
	return r.Action.Status, nil
}

func (m *Manager) execute(ctx context.Context, budget, id string, t btypes.ExecutionType) error {
	_, err := m.Budgets.ExecuteBudgetAction(ctx, &budgets.ExecuteBudgetActionInput{AccountId: aws.String(m.Account),
		BudgetName: aws.String(budget), ActionId: aws.String(id), ExecutionType: t})
	return err
}

func (m *Manager) waitWhile(ctx context.Context, budget, id string, busy btypes.ActionStatus) (btypes.ActionStatus, error) {
	poll, wait := m.Poll, m.Wait
	if poll == 0 {
		poll = time.Second
	}
	if wait == 0 {
		wait = 60 * time.Second
	}
	deadline := m.now().Add(wait)
	for {
		st, err := m.actionStatus(ctx, budget, id)
		if err != nil || st != busy {
			return st, err
		}
		if m.now().After(deadline) {
			return st, fmt.Errorf("budget action of %s still %s after %s", budget, st, wait)
		}
		m.sleep(poll)
	}
}

// ReverseAndWait reverses an executed action and waits for REVERSE_SUCCESS.
func (m *Manager) ReverseAndWait(ctx context.Context, budget, id string) error {
	if err := m.execute(ctx, budget, id, btypes.ExecutionTypeReverseBudgetAction); err != nil {
		return fmt.Errorf("reversing the pause of %s: %w", budget, err)
	}
	st, err := m.waitWhile(ctx, budget, id, btypes.ActionStatusReverseInProgress)
	if err != nil {
		return err
	}
	if st != btypes.ActionStatusReverseSuccess {
		return fmt.Errorf("reversing the pause of %s ended in %s", budget, st)
	}
	return nil
}

// Reset re-arms a reversed action (REVERSE_SUCCESS → STANDBY).
func (m *Manager) Reset(ctx context.Context, budget, id string) error {
	if err := m.execute(ctx, budget, id, btypes.ExecutionTypeResetBudgetAction); err != nil {
		return fmt.Errorf("re-arming the pause of %s: %w", budget, err)
	}
	st, err := m.waitWhile(ctx, budget, id, btypes.ActionStatusResetInProgress)
	if err != nil {
		return err
	}
	if st != btypes.ActionStatusStandby && st != btypes.ActionStatusPending {
		return fmt.Errorf("re-arming the pause of %s ended in %s", budget, st)
	}
	return nil
}

func isNoSuchEntity(err error) bool {
	var nse *itypes.NoSuchEntityException
	return errors.As(err, &nse)
}
