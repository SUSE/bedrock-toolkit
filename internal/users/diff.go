// Package users plans and applies the users: section (personal roles, budgets, pause actions).
package users

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/pause"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
)

// Observed is a user's current state in AWS, in plain values so Diff can be tested.
type Observed struct {
	RoleExists   bool
	RoleID       string
	RoleDrift    []string
	RoleIAMUsers []string

	BudgetExists  bool
	BudgetID      string
	Limit         float64
	FilterOK      bool
	Spend         float64
	Forecast      float64
	Alerts        map[int][]string // alert threshold % → non-pause subscriber addresses
	ExtraNotified int              // notifications that aren't alerts bedrock-admin makes

	PauseNotifyExists    bool  // SNS pause notification for bedrock-pause-<id> exists
	PauseThreshold       int   // threshold % of the SNS pause notification
	ExtraPauseThresholds []int // duplicate SNS pause notifications to clean up

	// Legacy Budget Action fields (present only until the user is migrated to SNS pausing).
	ActionExists      bool
	ActionID          string
	ActionShapeOK     bool
	ActionThreshold   int
	ActionSubscribers []string
	ActionUsers       []string // IAM users the legacy action denies

	Pause pause.Status

	IAM IAMUserState
}

// Change is what apply must do for one user, and how plan describes it.
type Change struct {
	Op       plan.Op
	Details  []string
	Notes    []string
	Warnings []string
	NeedsYes bool

	FixIAMUser bool
	// ActionUsers is the IAM users associated with this user's role.
	ActionUsers []string
	// PauseIAMUsers and UnpauseIAMUsers keep a paused user's IAM users in step with iam_user changes.
	PauseIAMUsers, UnpauseIAMUsers []string

	CreateRole, FixRole                 bool
	CreateBudget, UpdateBudget          bool
	SyncNotifications                   bool
	MigrateAction                       bool
	AddAlerts, RemoveAlerts, ResubAlert []int
	Rearm                               bool
	RearmReason                         string
}

// USD formats an amount the way plan and usage show it: 50, 52.10.
func USD(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

// Money formats an amount with a dollar sign and cents: $52.10.
func Money(v float64) string { return "$" + strconv.FormatFloat(v, 'f', 2, 64) }

func alertList(a []int) string {
	if len(a) == 0 {
		return "none"
	}
	s := make([]string, len(a))
	for i, v := range a {
		s[i] = strconv.Itoa(v) + "%"
	}
	return strings.Join(s, " ")
}

// actionUsers is the IAM users a user's pause action denies: the file's iam_user, once it exists
// under that exact name and isn't another id's.
func actionUsers(want config.Resolved, o IAMUserState, id string) []string {
	if want.IAMUser == "" || !o.Exists || o.Name != want.IAMUser || (o.ID != "" && o.ID != id) {
		return nil
	}
	return []string{want.IAMUser}
}

func userList(u []string) string {
	if len(u) == 0 {
		return "none"
	}
	return strings.Join(u, ",")
}

// Diff compares a configured user with what exists. id is this config's id.
func Diff(want config.Resolved, o Observed, id string, now time.Time) Change {
	c := diffRoleAndBudget(want, o, id, now)
	c.ActionUsers = actionUsers(want, o.IAM, id)
	if c.Op == plan.Conflict {
		return c
	}
	details, warnings, fix := diffIAMUser(want, o.IAM, id)
	c.Warnings = warnings
	if fix {
		c.FixIAMUser = true
		c.Details = append(c.Details, details...)
		if c.Op == plan.OK {
			c.Op = plan.Update
		}
	}
	return c
}

func diffRoleAndBudget(want config.Resolved, o Observed, id string, now time.Time) Change {
	var c Change
	if o.RoleExists && o.RoleID != id {
		c.Op = plan.Conflict
		if o.RoleID == "" {
			c.Details = []string{"role " + want.RoleName + " exists but was not created by bedrock-admin; left alone"}
		} else {
			c.Details = []string{"role " + want.RoleName + " is managed by " + o.RoleID + "; left alone"}
		}
		return c
	}
	if o.BudgetExists && o.BudgetID != id {
		c.Op = plan.Conflict
		owner := "was not created by bedrock-admin"
		if o.BudgetID != "" {
			owner = "is managed by " + o.BudgetID
		}
		c.Details = []string{"budget " + want.BudgetName + " " + owner + "; left alone"}
		return c
	}
	if !o.RoleExists {
		c.Op, c.CreateRole = plan.Create, true
		c.Details = []string{"onboard, limit " + USD(want.LimitUSD)}
		if !o.BudgetExists {
			c.CreateBudget = true
			return c
		}
	} else if len(o.RoleDrift) > 0 {
		c.FixRole = true
		c.Details = append(c.Details, o.RoleDrift...)
	}
	if !o.BudgetExists {
		c.CreateBudget = true
		c.Details = append(c.Details, "budget missing, create it")
		c.Notes = append(c.Notes, "new pause starts armed")
		c.Op = plan.Update
		return c
	}

	limitChanged := o.Limit != want.LimitUSD
	if limitChanged {
		c.UpdateBudget = true
		c.Details = append(c.Details, "limit "+USD(o.Limit)+" → "+USD(want.LimitUSD))
	}
	if !o.FilterOK {
		c.UpdateBudget = true
		c.Details = append(c.Details, "budget filter changed outside the file")
	}

	have := make([]int, 0, len(o.Alerts))
	for p := range o.Alerts {
		have = append(have, p)
	}
	sort.Ints(have)
	if !slices.Equal(have, want.AlertAtPercent) {
		c.Details = append(c.Details, "alerts "+alertList(have)+" → "+alertList(want.AlertAtPercent))
	}
	notifyChanged := false
	recipients := want.NotifyEmails()
	// Each distinct old list is shown, so the plan previews every recipient that goes away.
	var previous [][]string
	addPrevious := func(subs []string) {
		if !slices.ContainsFunc(previous, func(p []string) bool { return sameSubscribers(p, subs) }) {
			previous = append(previous, subs)
		}
	}
	for _, p := range want.AlertAtPercent {
		subs, ok := o.Alerts[p]
		if !ok {
			c.AddAlerts = append(c.AddAlerts, p)
			c.SyncNotifications = true
		} else if !sameSubscribers(subs, recipients) {
			c.ResubAlert = append(c.ResubAlert, p)
			c.SyncNotifications = true
			addPrevious(subs)
			notifyChanged = true
		}
	}
	for _, p := range have {
		if !slices.Contains(want.AlertAtPercent, p) {
			c.RemoveAlerts = append(c.RemoveAlerts, p)
			c.SyncNotifications = true
		}
	}

	thresholdChanged := false
	switch {
	case !o.PauseNotifyExists && o.ActionExists:
		c.SyncNotifications = true
		c.MigrateAction = true
		if o.ActionThreshold != want.PauseAtPercent {
			thresholdChanged = true
			c.Details = append(c.Details, fmt.Sprintf("pause_at %d%% → %d%%", o.ActionThreshold, want.PauseAtPercent))
		}
		c.Details = append(c.Details, "migrate pause from Budget Action to SNS")
	case !o.PauseNotifyExists:
		c.SyncNotifications = true
		c.Details = append(c.Details, "pause notification missing, create it")
		c.Notes = append(c.Notes, "new pause starts armed")
	default:
		if o.PauseThreshold != want.PauseAtPercent {
			thresholdChanged = true
			c.SyncNotifications = true
			c.Details = append(c.Details, fmt.Sprintf("pause_at %d%% → %d%%", o.PauseThreshold, want.PauseAtPercent))
		}
		if len(o.ExtraPauseThresholds) > 0 {
			c.SyncNotifications = true
			c.Details = append(c.Details, "remove duplicate pause notifications")
		}
		if o.ActionExists {
			c.MigrateAction = true
			c.Details = append(c.Details, "remove legacy budget action")
		}
	}

	haveUsers := o.RoleIAMUsers
	if len(haveUsers) == 0 {
		haveUsers = o.ActionUsers
	}
	if wantUsers := actionUsers(want, o.IAM, id); !slices.Equal(haveUsers, wantUsers) && (o.Pause.State == pause.Paused || o.Pause.State == pause.PausedByHand) {
		for _, u := range wantUsers {
			if !slices.Contains(haveUsers, u) {
				c.PauseIAMUsers = append(c.PauseIAMUsers, u)
			}
		}
		for _, u := range haveUsers {
			if !slices.Contains(wantUsers, u) {
				c.UnpauseIAMUsers = append(c.UnpauseIAMUsers, u)
			}
		}
		if len(c.PauseIAMUsers) > 0 || len(c.UnpauseIAMUsers) > 0 {
			c.Notes = append(c.Notes, "paused: the deny follows the IAM user change")
		}
	}
	if notifyChanged {
		for _, p := range previous {
			c.Details = append(c.Details, "notify "+userList(p)+" → "+userList(recipients))
		}
	}

	if (limitChanged || thresholdChanged) && (o.PauseNotifyExists || o.ActionExists) {
		c.Notes = append(c.Notes, triggerNotes(&c, want, o, limitChanged, thresholdChanged, now)...)
	}

	if len(c.Details) > 0 && c.Op == "" {
		c.Op = plan.Update
	}
	if c.Op == "" {
		c.Op = plan.OK
	}
	return c
}

// triggerNotes applies the "Limit changes" table.
func triggerNotes(c *Change, want config.Resolved, o Observed, limitChanged, thresholdChanged bool, now time.Time) []string {
	trigger := want.TriggerUSD()
	spent := Money(o.Spend)
	off := "pause off until " + pause.NextMonth(now).Format("Jan 2")
	withTrigger := func(s string) string {
		sep := ", "
		if s == "still over" {
			sep = ": "
		}
		if thresholdChanged {
			return s + sep + "trigger " + Money(trigger) + ", spent " + spent
		}
		return s + sep + "spent " + spent
	}
	switch o.Pause.State {
	case pause.Armed:
		if trigger <= o.Spend {
			return []string{"warning: spent " + spent + ", will be paused"}
		}
	case pause.Paused:
		if trigger > o.Spend {
			c.Rearm = true
			if limitChanged {
				c.RearmReason = "limit raised to $" + USD(want.LimitUSD) + " in bedrock.yaml"
			} else {
				c.RearmReason = fmt.Sprintf("pause_at_percent raised to %d%% in bedrock.yaml", want.PauseAtPercent)
			}
			return []string{withTrigger("paused → unpaused")}
		}
		return []string{withTrigger("still over") + ", stays paused"}
	case pause.PausedByHand:
		return []string{"paused by hand, unchanged"}
	case pause.Off:
		if trigger <= o.Spend {
			return []string{off + ", unchanged", "warning: " + off + "; spending is not capped"}
		}
		return []string{off + ", unchanged"}
	}
	return nil
}
