package users

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/budgets"
	btypes "github.com/aws/aws-sdk-go-v2/service/budgets/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	itypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/iamrole"
	"github.com/SUSE/bedrock-toolkit/internal/par"
	"github.com/SUSE/bedrock-toolkit/internal/pause"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// MaxSession is the personal role session length.
const MaxSession = 3600

// Env is what planning users needs.
type Env struct {
	C     *awsx.Clients
	Cfg   *config.Config
	Pause *pause.Manager
	Out   io.Writer
	Now   func() time.Time
	// ProfileRegion is the admin profile's region; setup commands add --region when it differs.
	ProfileRegion string
}

func (e *Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// NewPause builds the pause manager for these clients.
func NewPause(c *awsx.Clients, id string) *pause.Manager {
	return &pause.Manager{Budgets: c.Budgets, IAM: c.IAM, Account: c.Account, ID: id, Poll: 3 * time.Second, Wait: 5 * time.Minute}
}

// RoleSpec is the personal role of a user.
func RoleSpec(cfg *config.Config, account string, u config.Resolved) iamrole.Spec {
	return iamrole.Spec{Name: u.RoleName, Path: policy.UserPath(cfg.ID),
		Description: "Personal Bedrock role of " + u.Email,
		Trust:       policy.UserTrust(account, u.Email, u.IAMUser), InlineName: policy.InvokePolicyName,
		Inline: policy.UserInvoke(account, cfg.ID, u.RoleName, u.BudgetName, cfg.CostExport.Bucket, WebSearchRegion(cfg), cfg.AllowedModels()), MaxSession: MaxSession,
		Tags: map[string]string{policy.OwnerTag: u.Email, policy.ProductTag: u.Product, policy.IDTag: cfg.ID,
			policy.UsageTag: "s3://" + cfg.CostExport.Bucket + "/" + policy.UserUsagePrefix(cfg.ID, u.RoleName)}}
}

// WebSearchRegion is the region personal roles may search in, or "" when web search is off.
func WebSearchRegion(cfg *config.Config) string {
	if cfg.WebSearch.Enabled {
		return cfg.Region
	}
	return ""
}

// SetupCommand is the command to send the user: bedrock configure (sso, or access-key for an IAM
// user) to create the profile they sign in with, then bedrock setup.
func SetupCommand(cfg *config.Config, account, profileRegion string, u config.Resolved) string {
	cmd := "bedrock setup"
	regionSet := profileRegion != "" && cfg.Region != profileRegion
	sso := u.IAMUser == "" && cfg.SSO.StartURL != ""
	// The SSO profile configure sso creates already has the Bedrock region.
	if regionSet && !sso {
		cmd += " --region " + cfg.Region
	}
	if u.CustomName {
		cmd += " --role-arn " + policy.UserRoleArn(account, cfg.ID, u.RoleName)
	} else {
		cmd += " --id " + cfg.Display()
	}
	switch {
	case u.IAMUser != "":
		cmd = "bedrock configure access-key && " + cmd + " --source-profile " + KeyProfile
		// An access key profile has no region.
		if !regionSet {
			cmd += " --default-region " + cfg.Region
		}
	case sso:
		conf := "bedrock configure sso --start-url " + cfg.SSO.StartURL + " --sso-region " + cfg.SSO.Region + " --account " + account
		if cfg.SSO.Role != "" {
			conf += " --role " + cfg.SSO.Role
		}
		cmd = conf + " --region " + cfg.Region + " && " + cmd
	}
	return cmd
}

// KeyProfile is the credentials profile bedrock configure access-key writes.
const KeyProfile = "bedrock-key"

func budgetArn(account, name string) string {
	return fmt.Sprintf("arn:aws:budgets::%s:budget/%s", account, name)
}

// BudgetID reads a budget's bedrock-admin:id tag.
func BudgetID(ctx context.Context, c *budgets.Client, account, name string) (string, error) {
	r, err := c.ListTagsForResource(ctx, &budgets.ListTagsForResourceInput{ResourceARN: aws.String(budgetArn(account, name))})
	if err != nil {
		return "", err
	}
	for _, t := range r.ResourceTags {
		if aws.ToString(t.Key) == policy.IDTag {
			return aws.ToString(t.Value), nil
		}
	}
	return "", nil
}

func amount(s *btypes.Spend) float64 {
	if s == nil {
		return 0
	}
	v, _ := strconv.ParseFloat(aws.ToString(s.Amount), 64)
	return v
}

// Spend returns the budget's actual and forecast spend this month.
func Spend(b *btypes.Budget) (actual, forecast float64) {
	if b == nil || b.CalculatedSpend == nil {
		return 0, 0
	}
	return amount(b.CalculatedSpend.ActualSpend), amount(b.CalculatedSpend.ForecastedSpend)
}

func filterOK(b *btypes.Budget, email string) bool {
	f := b.FilterExpression
	return f != nil && f.Tags != nil && aws.ToString(f.Tags.Key) == policy.CostAllocationOwnerTag &&
		slices.Equal(f.Tags.Values, []string{email})
}

func isAlert(n btypes.Notification) bool {
	return n.NotificationType == btypes.NotificationTypeActual && n.ComparisonOperator == btypes.ComparisonOperatorGreaterThan &&
		// AWS omits ThresholdType when it is the default, PERCENTAGE.
		(n.ThresholdType == btypes.ThresholdTypePercentage || n.ThresholdType == "")
}

func subscribers(subs []btypes.Subscriber) []string {
	var out []string
	for _, s := range subs {
		out = append(out, aws.ToString(s.Address))
	}
	sort.Strings(out)
	return out
}

// Observe reads one user's state.
func (e *Env) Observe(ctx context.Context, u config.Resolved) (Observed, error) {
	var o Observed
	acct := e.C.Account
	st, err := iamrole.Observe(ctx, e.C.IAM, RoleSpec(e.Cfg, acct, u))
	if err != nil {
		return o, err
	}
	o.RoleExists, o.RoleID, o.RoleDrift = st.Exists, st.ID(), st.Drift
	if o.RoleExists {
		if o.RoleIAMUsers, err = e.Pause.RoleIAMUsers(ctx, u.RoleName); err != nil {
			return o, fmt.Errorf("reading trust policy of %s: %w", u.RoleName, err)
		}
	}
	if u.IAMUser != "" {
		if o.IAM, err = e.observeIAMUser(ctx, u.IAMUser); err != nil {
			return o, err
		}
	}
	b, err := e.C.Budgets.DescribeBudget(ctx, &budgets.DescribeBudgetInput{AccountId: aws.String(acct), BudgetName: aws.String(u.BudgetName)})
	if err != nil {
		var nf *btypes.NotFoundException
		if errors.As(err, &nf) {
			return o, nil
		}
		return o, fmt.Errorf("reading budget %s: %w", u.BudgetName, err)
	}
	o.BudgetExists = true
	if o.BudgetID, err = BudgetID(ctx, e.C.Budgets, acct, u.BudgetName); err != nil {
		return o, fmt.Errorf("reading tags of budget %s: %w", u.BudgetName, err)
	}
	o.Limit = amount(b.Budget.BudgetLimit)
	o.FilterOK = filterOK(b.Budget, u.Email)
	o.Spend, o.Forecast = Spend(b.Budget)
	o.Alerts = map[int][]string{}
	ns, err := e.C.Budgets.DescribeNotificationsForBudget(ctx, &budgets.DescribeNotificationsForBudgetInput{
		AccountId: aws.String(acct), BudgetName: aws.String(u.BudgetName)})
	if err != nil {
		return o, fmt.Errorf("reading alerts of %s: %w", u.BudgetName, err)
	}
	for _, n := range ns.Notifications {
		if !isAlert(n) || n.Threshold != float64(int(n.Threshold)) {
			o.ExtraNotified++
			continue
		}
		s, err := e.C.Budgets.DescribeSubscribersForNotification(ctx, &budgets.DescribeSubscribersForNotificationInput{
			AccountId: aws.String(acct), BudgetName: aws.String(u.BudgetName), Notification: &n})
		if err != nil {
			return o, err
		}
		p := int(n.Threshold)
		var other []string
		hasPause := false
		for _, sub := range s.Subscribers {
			addr := aws.ToString(sub.Address)
			if sub.SubscriptionType == btypes.SubscriptionTypeSns && pause.IsPauseTopicArn(addr, acct, e.Cfg.ID) {
				hasPause = true
				continue
			}
			other = append(other, addr)
		}
		sort.Strings(other)
		if hasPause {
			if !o.PauseNotifyExists {
				o.PauseNotifyExists = true
				o.PauseThreshold = p
			} else {
				o.ExtraPauseThresholds = append(o.ExtraPauseThresholds, p)
			}
		}
		if len(other) > 0 {
			o.Alerts[p] = other
		}
	}
	a, err := e.Pause.Action(ctx, u.BudgetName)
	if err != nil {
		return o, fmt.Errorf("reading the pause action of %s: %w", u.BudgetName, err)
	}
	if a != nil {
		o.ActionExists, o.ActionID = true, aws.ToString(a.ActionId)
		o.ActionShapeOK = actionShapeOK(*a, acct, e.Cfg.ID, u.RoleName)
		if a.ActionThreshold != nil {
			o.ActionThreshold = int(a.ActionThreshold.ActionThresholdValue)
		}
		o.ActionSubscribers = subscribers(a.Subscribers)
		if a.Definition != nil && a.Definition.IamActionDefinition != nil {
			o.ActionUsers = a.Definition.IamActionDefinition.Users
		}
	}
	if o.RoleExists {
		if o.Pause, err = e.Pause.StatusForNotify(ctx, u.RoleName, u.BudgetName, o.PauseNotifyExists, a); err != nil {
			return o, err
		}
	}
	return o, nil
}

// observeConcurrency bounds parallel reads; the Budgets API throttles (the SDK retries) above a few
// requests per second.
const observeConcurrency = 5

// Parallel runs fn(0) … fn(n-1), at most observeConcurrency at a time; see par.Do.
func Parallel(n int, fn func(i int) error) error { return par.Do(n, observeConcurrency, fn) }

// observeAll observes the users in parallel and returns them in the same order.
func (e *Env) observeAll(ctx context.Context, us []config.Resolved) ([]Observed, error) {
	out := make([]Observed, len(us))
	err := Parallel(len(us), func(i int) error {
		var err error
		out[i], err = e.Observe(ctx, us[i])
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// actionShapeOK checks the action apart from its IAM users, which apply updates in place.
func actionShapeOK(a btypes.Action, acct, id, role string) bool {
	if a.Definition == nil || a.Definition.IamActionDefinition == nil {
		return false
	}
	d := a.Definition.IamActionDefinition
	return aws.ToString(d.PolicyArn) == policy.DenyPolicyArn(acct, id) && a.NotificationType == btypes.NotificationTypeActual && a.ApprovalModel == btypes.ApprovalModelAuto &&
		a.ActionThreshold != nil && a.ActionThreshold.ActionThresholdType == btypes.ThresholdTypePercentage &&
		aws.ToString(a.ExecutionRoleArn) == policy.BudgetActionsRoleArn(acct, id) &&
		slices.Equal(d.Roles, []string{role}) && len(d.Groups) == 0
}

// Plan returns one item per configured user, then one per managed user to remove and per
// unmanaged role. noDelete turns removals into notes.
func (e *Env) Plan(ctx context.Context, noDelete bool) ([]*plan.Item, error) {
	var out []*plan.Item
	want := map[string]bool{}
	resolved := e.Cfg.Resolve()
	observed, err := e.observeAll(ctx, resolved)
	if err != nil {
		return nil, err
	}
	for i, u := range resolved {
		want[u.RoleName] = true
		o := observed[i]
		c := Diff(u, o, e.Cfg.ID, e.now())
		it := &plan.Item{Section: "users", Target: u.Email, Email: u.Email, Op: c.Op, Details: c.Details, Notes: c.Notes, Warnings: c.Warnings,
			NeedsYes: c.NeedsYes, SetupCommand: SetupCommand(e.Cfg, e.C.Account, e.ProfileRegion, u)}
		if o.RoleExists {
			it.Pause = o.Pause.Text(e.now())
		}
		if c.Op == plan.OK {
			it.Status = "no changes"
		}
		if c.Op == plan.Create || c.Op == plan.Update {
			u, o, c := u, o, c
			it.Apply = func(ctx context.Context) error { return e.apply(ctx, u, o, c) }
		}
		out = append(out, it)
	}
	roles, err := account.UserRoles(ctx, e.C.IAM, e.Cfg.ID)
	if err != nil {
		return nil, fmt.Errorf("listing personal roles: %w", err)
	}
	for _, role := range roles {
		if want[role] {
			continue
		}
		tags, err := e.Pause.RoleTags(ctx, role)
		if err != nil {
			return nil, err
		}
		who := tags[policy.OwnerTag]
		if who == "" {
			who = role
		}
		it := &plan.Item{Section: "users", Target: who, Email: tags[policy.OwnerTag]}
		switch id := tags[policy.IDTag]; id {
		case e.Cfg.ID:
			it.Op, it.Details = plan.Delete, []string{"offboard"}
			if noDelete {
				it.Op, it.Details, it.Status = plan.Info, nil, "offboard skipped (--no-delete)"
			} else {
				it.NeedsYes = true
				it.Apply = func(ctx context.Context) error { return e.remove(ctx, role, policy.BudgetForRole(role)) }
			}
		case "":
			it.Op, it.Status = plan.Info, "not managed (role "+role+" has no "+policy.IDTag+" tag)"
		default:
			it.Op, it.Status = plan.Info, "not managed (id "+id+")"
		}
		out = append(out, it)
	}
	iamUsers, err := e.planIAMUserRemovals(ctx, noDelete)
	if err != nil {
		return nil, err
	}
	out = append(out, iamUsers...)
	if legacy, err := e.planLegacyActionsRoleCleanup(ctx); err != nil {
		return nil, err
	} else if legacy != nil {
		out = append(out, legacy)
	}
	return out, nil
}

// planLegacyActionsRoleCleanup plans removing the legacy bedrock-budget-actions-<id> role after
// all users have migrated off AWS Budget Actions.
func (e *Env) planLegacyActionsRoleCleanup(ctx context.Context) (*plan.Item, error) {
	name := policy.BudgetActionsRole(e.Cfg.ID)
	st, err := iamrole.Observe(ctx, e.C.IAM, iamrole.Spec{Name: name, Path: policy.Path})
	if err != nil || !st.Exists || st.ID() != e.Cfg.ID {
		return nil, err
	}
	return &plan.Item{
		Section: "account",
		Step:    "1.3",
		Target:  "legacy budget actions role " + name,
		Op:      plan.Delete,
		Details: []string{"remove (replaced by SNS pause topic)"},
		Apply: func(ctx context.Context) error {
			rem, err := e.Pause.LegacyPauseActions(ctx)
			if err != nil {
				return fmt.Errorf("checking remaining legacy budget actions: %w", err)
			}
			if len(rem) > 0 {
				return fmt.Errorf("cannot remove %s yet: %d legacy budget action(s) still remain", name, len(rem))
			}
			return iamrole.Delete(ctx, e.C.IAM, name)
		},
	}, nil
}

func (e *Env) wantBudget(u config.Resolved) *btypes.Budget {
	return &btypes.Budget{BudgetName: aws.String(u.BudgetName), BudgetType: btypes.BudgetTypeCost, TimeUnit: btypes.TimeUnitMonthly,
		BudgetLimit: &btypes.Spend{Amount: aws.String(strconv.FormatFloat(u.LimitUSD, 'f', 2, 64)), Unit: aws.String("USD")},
		FilterExpression: &btypes.Expression{Tags: &btypes.TagValues{Key: aws.String(policy.CostAllocationOwnerTag),
			Values: []string{u.Email}, MatchOptions: []btypes.MatchOption{btypes.MatchOptionEquals}}},
		Metrics: []btypes.Metric{btypes.MetricUnblendedCost}}
}

func alert(p int) *btypes.Notification {
	return &btypes.Notification{NotificationType: btypes.NotificationTypeActual, ComparisonOperator: btypes.ComparisonOperatorGreaterThan,
		Threshold: float64(p), ThresholdType: btypes.ThresholdTypePercentage}
}

func subscriber(addr string) *btypes.Subscriber {
	if strings.HasPrefix(addr, "arn:") && !strings.Contains(addr, "@") {
		return &btypes.Subscriber{SubscriptionType: btypes.SubscriptionTypeSns, Address: aws.String(addr)}
	}
	return emailSubscriber(addr)
}

func emailSubscriber(addr string) *btypes.Subscriber {
	return &btypes.Subscriber{SubscriptionType: btypes.SubscriptionTypeEmail, Address: aws.String(addr)}
}

func subscribersFor(addresses []string) []btypes.Subscriber {
	out := make([]btypes.Subscriber, 0, len(addresses))
	for _, addr := range addresses {
		out = append(out, *subscriber(addr))
	}
	return out
}

func missingSubscribers(from, other []string) []string {
	return slices.DeleteFunc(slices.Clone(from), func(addr string) bool {
		return slices.ContainsFunc(other, func(candidate string) bool {
			return addr == candidate || (config.IsEmail(addr) && config.IsEmail(candidate) && strings.EqualFold(addr, candidate))
		})
	})
}

func sameSubscribers(a, b []string) bool {
	return len(a) == len(b) && len(missingSubscribers(a, b)) == 0 && len(missingSubscribers(b, a)) == 0
}

func (e *Env) reconcileSubscribers(ctx context.Context, budget string, p int, have, want []string) error {
	acct, bn, n := aws.String(e.C.Account), aws.String(budget), alert(p)
	add, remove := missingSubscribers(want, have), missingSubscribers(have, want)
	// Swap first so the notification never becomes empty or exceeds the subscriber limit.
	// Replace old EMAIL subscribers before any SNS subscriber to stay within the EMAIL limit.
	sort.SliceStable(remove, func(i, j int) bool {
		return subscriber(remove[i]).SubscriptionType < subscriber(remove[j]).SubscriptionType
	})
	for len(add) > 0 && len(remove) > 0 {
		if _, err := e.C.Budgets.UpdateSubscriber(ctx, &budgets.UpdateSubscriberInput{AccountId: acct, BudgetName: bn,
			Notification: n, OldSubscriber: subscriber(remove[0]), NewSubscriber: subscriber(add[0])}); err != nil {
			return err
		}
		add, remove = add[1:], remove[1:]
	}
	for _, addr := range remove {
		if _, err := e.C.Budgets.DeleteSubscriber(ctx, &budgets.DeleteSubscriberInput{AccountId: acct, BudgetName: bn,
			Notification: n, Subscriber: subscriber(addr)}); err != nil {
			return err
		}
	}
	for _, sub := range subscribersFor(add) {
		if _, err := e.C.Budgets.CreateSubscriber(ctx, &budgets.CreateSubscriberInput{AccountId: acct, BudgetName: bn,
			Notification: n, Subscriber: &sub}); err != nil {
			return err
		}
	}
	return nil
}

// wantNotifications builds the merged map of threshold % -> subscriber addresses (EMAIL alerts
// plus the setup's SNS pause topic at PauseAtPercent).
func wantNotifications(u config.Resolved, topicArn string) map[int][]string {
	out := map[int][]string{}
	recipients := u.NotifyEmails()
	for _, p := range u.AlertAtPercent {
		out[p] = append(out[p], recipients...)
	}
	if u.PauseAtPercent > 0 && topicArn != "" {
		out[u.PauseAtPercent] = append(out[u.PauseAtPercent], topicArn)
	}
	return out
}

// haveNotifications reconstructs the current threshold % -> subscriber addresses map from Observed.
func haveNotifications(o Observed, topicArn string) map[int][]string {
	out := map[int][]string{}
	for p, subs := range o.Alerts {
		out[p] = slices.Clone(subs)
	}
	if o.PauseNotifyExists && topicArn != "" {
		out[o.PauseThreshold] = append(out[o.PauseThreshold], topicArn)
		for _, p := range o.ExtraPauseThresholds {
			out[p] = append(out[p], topicArn)
		}
	}
	return out
}

func sortedThresholds(m map[int][]string) []int {
	out := make([]int, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

func (e *Env) syncNotifications(ctx context.Context, u config.Resolved, o Observed, topicArn string) error {
	acct, bn := aws.String(e.C.Account), aws.String(u.BudgetName)
	have := haveNotifications(o, topicArn)
	want := wantNotifications(u, topicArn)

	// Create and update wanted notifications first (so the SNS pause subscriber is active before
	// removing any old threshold or legacy Budget Action).
	for _, p := range sortedThresholds(want) {
		if _, exists := have[p]; !exists {
			if _, err := e.C.Budgets.CreateNotification(ctx, &budgets.CreateNotificationInput{
				AccountId: acct, BudgetName: bn,
				Notification: alert(p), Subscribers: subscribersFor(want[p]),
			}); err != nil {
				return fmt.Errorf("adding the %d%% notification of %s: %w", p, u.BudgetName, err)
			}
			continue
		}
		if !sameSubscribers(have[p], want[p]) {
			if err := e.reconcileSubscribers(ctx, u.BudgetName, p, have[p], want[p]); err != nil {
				return fmt.Errorf("updating subscribers for the %d%% notification of %s: %w", p, u.BudgetName, err)
			}
		}
	}
	for _, p := range sortedThresholds(have) {
		if _, needed := want[p]; !needed {
			if _, err := e.C.Budgets.DeleteNotification(ctx, &budgets.DeleteNotificationInput{
				AccountId: acct, BudgetName: bn, Notification: alert(p),
			}); err != nil {
				return fmt.Errorf("removing the %d%% notification of %s: %w", p, u.BudgetName, err)
			}
		}
	}
	return nil
}

func (e *Env) apply(ctx context.Context, u config.Resolved, o Observed, c Change) error {
	acct := aws.String(e.C.Account)
	topicArn := policy.PauseTopicArn(e.Cfg.Region, e.C.Account, e.Cfg.ID)
	spec := RoleSpec(e.Cfg, e.C.Account, u)
	if c.CreateRole {
		if err := iamrole.Create(ctx, e.C.IAM, spec); err != nil {
			return err
		}
	} else if c.FixRole {
		st, err := iamrole.Observe(ctx, e.C.IAM, spec)
		if err != nil {
			return err
		}
		if err := iamrole.Fix(ctx, e.C.IAM, spec, st); err != nil {
			return err
		}
	}
	if c.CreateBudget {
		want := wantNotifications(u, topicArn)
		var ns []btypes.NotificationWithSubscribers
		for _, p := range sortedThresholds(want) {
			ns = append(ns, btypes.NotificationWithSubscribers{
				Notification: alert(p),
				Subscribers:  subscribersFor(want[p]),
			})
		}
		if _, err := e.C.Budgets.CreateBudget(ctx, &budgets.CreateBudgetInput{AccountId: acct, Budget: e.wantBudget(u),
			NotificationsWithSubscribers: ns,
			ResourceTags:                 []btypes.ResourceTag{{Key: aws.String(policy.IDTag), Value: aws.String(e.Cfg.ID)}}}); err != nil {
			return fmt.Errorf("creating budget %s: %w", u.BudgetName, err)
		}
	}
	if c.UpdateBudget {
		if _, err := e.C.Budgets.UpdateBudget(ctx, &budgets.UpdateBudgetInput{AccountId: acct, NewBudget: e.wantBudget(u)}); err != nil {
			return fmt.Errorf("updating budget %s: %w", u.BudgetName, err)
		}
	}
	if c.SyncNotifications && !c.CreateBudget {
		if err := e.syncNotifications(ctx, u, o, topicArn); err != nil {
			return err
		}
	}
	if c.MigrateAction && o.ActionExists {
		if err := e.migrateLegacyAction(ctx, u, o, c); err != nil {
			return err
		}
	}
	if c.FixIAMUser {
		if err := e.fixIAMUser(ctx, u); err != nil {
			return err
		}
	}
	if err := e.Pause.AttachToUsers(ctx, c.PauseIAMUsers); err != nil {
		return err
	}
	if err := e.Pause.DetachFromUsers(ctx, c.UnpauseIAMUsers); err != nil {
		return err
	}
	if c.Rearm {
		actionID := o.ActionID
		if c.MigrateAction {
			actionID = ""
		}
		if err := e.Pause.UnpauseAndRearm(ctx, u.RoleName, u.BudgetName, actionID, c.ActionUsers, "bedrock-admin apply ("+
			awsx.Identity(e.C.CallerArn)+")", c.RearmReason); err != nil {
			return err
		}
	}
	return nil
}

// migrateLegacyAction stamps equivalent role tags for a paused or off legacy Budget Action before
// deleting it, so migration has zero gap.
func (e *Env) migrateLegacyAction(ctx context.Context, u config.Resolved, o Observed, c Change) error {
	wasPaused := btypes.ActionStatus(o.Pause.ActionStatus) == btypes.ActionStatusExecutionSuccess
	wasOff := btypes.ActionStatus(o.Pause.ActionStatus) == btypes.ActionStatusReverseSuccess
	iamUsers := c.ActionUsers
	if len(iamUsers) == 0 {
		iamUsers = o.ActionUsers
	}

	var pausedAt time.Time
	if wasPaused && !c.Rearm {
		pausedAt = o.Pause.PausedAt
		if pausedAt.IsZero() {
			pausedAt = e.now()
		}
		if err := e.Pause.BudgetPause(ctx, u.RoleName, iamUsers, pausedAt); err != nil {
			return fmt.Errorf("stamping budget pause tag before migrating %s: %w", u.BudgetName, err)
		}
	} else if wasOff {
		if _, err := e.C.IAM.TagRole(ctx, &iam.TagRoleInput{
			RoleName: aws.String(u.RoleName),
			Tags: []itypes.Tag{{
				Key:   aws.String(pause.TagUnpausedForMonth),
				Value: aws.String(e.now().UTC().Format("2006-01")),
			}},
		}); err != nil {
			return fmt.Errorf("stamping unpaused-for-month tag before migrating %s: %w", u.BudgetName, err)
		}
	}

	if _, err := e.C.Budgets.DeleteBudgetAction(ctx, &budgets.DeleteBudgetActionInput{
		AccountId:  aws.String(e.C.Account),
		BudgetName: aws.String(u.BudgetName),
		ActionId:   aws.String(o.ActionID),
	}); err != nil {
		return fmt.Errorf("removing legacy pause action of %s: %w", u.BudgetName, err)
	}

	// Belt-and-suspenders: ensure bedrock-deny stays attached if the user was paused.
	if wasPaused && !c.Rearm {
		if err := e.Pause.BudgetPause(ctx, u.RoleName, iamUsers, pausedAt); err != nil {
			return fmt.Errorf("confirming pause policy after migrating %s: %w", u.BudgetName, err)
		}
	}
	return nil
}

// remove offboards a user: budget (with its actions), the role, then their daily usage files.
func (e *Env) remove(ctx context.Context, role, budget string) error {
	acct := aws.String(e.C.Account)
	r, err := e.C.Budgets.DescribeBudgetActionsForBudget(ctx, &budgets.DescribeBudgetActionsForBudgetInput{AccountId: acct, BudgetName: aws.String(budget)})
	var nf *btypes.NotFoundException
	switch {
	case errors.As(err, &nf):
	case err != nil:
		return err
	default:
		for _, a := range r.Actions {
			if _, err := e.C.Budgets.DeleteBudgetAction(ctx, &budgets.DeleteBudgetActionInput{AccountId: acct,
				BudgetName: aws.String(budget), ActionId: a.ActionId}); err != nil {
				return fmt.Errorf("removing the pause action of %s: %w", budget, err)
			}
		}
		if id, err := BudgetID(ctx, e.C.Budgets, e.C.Account, budget); err != nil {
			return err
		} else if id == e.Cfg.ID {
			if _, err := e.C.Budgets.DeleteBudget(ctx, &budgets.DeleteBudgetInput{AccountId: acct, BudgetName: aws.String(budget)}); err != nil {
				return fmt.Errorf("removing budget %s: %w", budget, err)
			}
		}
	}
	if err := iamrole.Delete(ctx, e.C.IAM, role); err != nil {
		return err
	}
	if e.C.S3 == nil {
		return nil
	}
	b := e.Cfg.CostExport.Bucket
	if err := awsx.DeletePrefix(ctx, e.C.BucketS3(ctx, b), b, policy.UserUsagePrefix(e.Cfg.ID, role)); err != nil {
		return fmt.Errorf("removing the usage files of %s: %w", role, err)
	}
	return nil
}

// Find resolves an email or name to a configured user, or to a role managed by this config.
func (e *Env) Find(ctx context.Context, who string) (config.Resolved, error) {
	if u, ok := e.Cfg.FindUser(who); ok {
		return u, nil
	}
	return config.Resolved{}, fmt.Errorf("%s is not in %s", who, e.Cfg.Path)
}
