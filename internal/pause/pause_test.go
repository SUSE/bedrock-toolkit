package pause

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/budgets"
	btypes "github.com/aws/aws-sdk-go-v2/service/budgets/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	itypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

const acct = "123456789012"

// fake is AWS Budgets plus IAM in memory. An action moves through *_IN_PROGRESS for one describe.
type fake struct {
	mu       sync.Mutex
	actions  map[string]*btypes.Action // by budget
	limits   map[string]string
	spends   map[string]string
	notifs   map[string]map[int][]btypes.Subscriber // budget -> threshold -> subscribers
	roles    map[string]itypes.Role                 // by role name
	tags     map[string]map[string]string           // by role
	deny     map[string]bool                        // role → bedrock-deny attached
	pending  map[string]btypes.ActionStatus
	executed []string
	listed   int // DescribeBudgetActionsForBudget calls
}

func newFake() *fake {
	return &fake{
		actions: map[string]*btypes.Action{},
		limits:  map[string]string{},
		spends:  map[string]string{},
		notifs:  map[string]map[int][]btypes.Subscriber{},
		roles:   map[string]itypes.Role{},
		tags:    map[string]map[string]string{},
		deny:    map[string]bool{},
		pending: map[string]btypes.ActionStatus{},
	}
}

func (f *fake) user(name, email string, status btypes.ActionStatus) {
	f.userIn(testID, name, email, status)
}

// userIn adds a legacy Budget Action user of the setup id.
func (f *fake) userIn(id, name, email string, status btypes.ActionStatus) {
	b, r := policy.BudgetName(id, name), policy.UserRoleName(id, name)
	f.actions[b] = &btypes.Action{ActionId: aws.String("id-" + name), BudgetName: aws.String(b), ActionType: btypes.ActionTypeIam,
		Status: status, ActionThreshold: &btypes.ActionThreshold{ActionThresholdValue: 100, ActionThresholdType: btypes.ThresholdTypePercentage},
		Definition: &btypes.Definition{IamActionDefinition: &btypes.IamActionDefinition{PolicyArn: aws.String(policy.DenyPolicyArn(acct, id)), Roles: []string{r}}}}
	f.limits[b] = "50.0"
	f.roles[r] = itypes.Role{RoleName: aws.String(r), Path: aws.String(policy.UserPath(id))}
	f.tags[r] = map[string]string{policy.IDTag: id, policy.OwnerTag: email}
	f.deny[r] = status == btypes.ActionStatusExecutionSuccess
}

// snsUser adds an SNS-migrated user of testID.
func (f *fake) snsUser(name, email string, limit, spend string, pausePct int) {
	f.snsUserIn(testID, name, email, limit, spend, pausePct)
}

func (f *fake) snsUserIn(id, name, email, limit, spend string, pausePct int) {
	b, r := policy.BudgetName(id, name), policy.UserRoleName(id, name)
	f.limits[b] = limit
	f.spends[b] = spend
	f.roles[r] = itypes.Role{RoleName: aws.String(r), Path: aws.String(policy.UserPath(id))}
	f.tags[r] = map[string]string{policy.IDTag: id, policy.OwnerTag: email}
	if pausePct > 0 {
		f.notifs[b] = map[int][]btypes.Subscriber{
			pausePct: {{
				SubscriptionType: btypes.SubscriptionTypeSns,
				Address:          aws.String(policy.PauseTopicArn("us-east-1", acct, id)),
			}},
		}
	}
}

func (f *fake) withTrustIAMUser(role, iamUser string) {
	doc := policy.UserTrust(acct, f.tags[role][policy.OwnerTag], iamUser)
	r := f.roles[role]
	r.AssumeRolePolicyDocument = aws.String(url.QueryEscape(doc))
	f.roles[role] = r
}

func (f *fake) DescribeBudgetAction(_ context.Context, in *budgets.DescribeBudgetActionInput, _ ...func(*budgets.Options)) (*budgets.DescribeBudgetActionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := aws.ToString(in.BudgetName)
	a := f.actions[b]
	if p, ok := f.pending[b]; ok {
		delete(f.pending, b)
		a.Status = p
		return &budgets.DescribeBudgetActionOutput{Action: &btypes.Action{Status: progress(p)}}, nil
	}
	cp := *a
	return &budgets.DescribeBudgetActionOutput{Action: &cp}, nil
}

func progress(final btypes.ActionStatus) btypes.ActionStatus {
	if final == btypes.ActionStatusReverseSuccess {
		return btypes.ActionStatusReverseInProgress
	}
	return btypes.ActionStatusResetInProgress
}

func (f *fake) ExecuteBudgetAction(_ context.Context, in *budgets.ExecuteBudgetActionInput, _ ...func(*budgets.Options)) (*budgets.ExecuteBudgetActionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := aws.ToString(in.BudgetName)
	a := f.actions[b]
	f.executed = append(f.executed, b+":"+string(in.ExecutionType))
	role := a.Definition.IamActionDefinition.Roles[0]
	switch in.ExecutionType {
	case btypes.ExecutionTypeReverseBudgetAction:
		if a.Status != btypes.ActionStatusExecutionSuccess {
			return nil, errors.New("not executed")
		}
		f.deny[role] = false
		for _, u := range a.Definition.IamActionDefinition.Users {
			f.deny["user/"+u] = false
		}
		f.pending[b] = btypes.ActionStatusReverseSuccess
	case btypes.ExecutionTypeResetBudgetAction:
		if a.Status != btypes.ActionStatusReverseSuccess {
			return nil, errors.New("not reversed")
		}
		f.pending[b] = btypes.ActionStatusStandby
	}
	return &budgets.ExecuteBudgetActionOutput{}, nil
}

func (f *fake) DescribeBudgetActionsForBudget(_ context.Context, in *budgets.DescribeBudgetActionsForBudgetInput, _ ...func(*budgets.Options)) (*budgets.DescribeBudgetActionsForBudgetOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed++
	a, ok := f.actions[aws.ToString(in.BudgetName)]
	if !ok {
		return nil, &btypes.NotFoundException{}
	}
	return &budgets.DescribeBudgetActionsForBudgetOutput{Actions: []btypes.Action{*a}}, nil
}

func (f *fake) DescribeBudgetActionsForAccount(context.Context, *budgets.DescribeBudgetActionsForAccountInput, ...func(*budgets.Options)) (*budgets.DescribeBudgetActionsForAccountOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &budgets.DescribeBudgetActionsForAccountOutput{}
	for _, a := range f.actions {
		out.Actions = append(out.Actions, *a)
	}
	return out, nil
}

func (f *fake) DescribeBudgetActionHistories(context.Context, *budgets.DescribeBudgetActionHistoriesInput, ...func(*budgets.Options)) (*budgets.DescribeBudgetActionHistoriesOutput, error) {
	ts := time.Date(2026, 10, 6, 9, 0, 0, 0, time.UTC)
	return &budgets.DescribeBudgetActionHistoriesOutput{ActionHistories: []btypes.ActionHistory{
		{Status: btypes.ActionStatusExecutionSuccess, Timestamp: &ts}}}, nil
}

func (f *fake) DescribeBudget(_ context.Context, in *budgets.DescribeBudgetInput, _ ...func(*budgets.Options)) (*budgets.DescribeBudgetOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := aws.ToString(in.BudgetName)
	l, ok := f.limits[b]
	if !ok {
		return nil, &btypes.NotFoundException{}
	}
	out := &budgets.DescribeBudgetOutput{
		Budget: &btypes.Budget{
			BudgetName:  aws.String(b),
			BudgetLimit: &btypes.Spend{Amount: aws.String(l), Unit: aws.String("USD")},
		},
	}
	if s := f.spends[b]; s != "" {
		out.Budget.CalculatedSpend = &btypes.CalculatedSpend{
			ActualSpend: &btypes.Spend{Amount: aws.String(s), Unit: aws.String("USD")},
		}
	}
	return out, nil
}

func (f *fake) DescribeBudgets(context.Context, *budgets.DescribeBudgetsInput, ...func(*budgets.Options)) (*budgets.DescribeBudgetsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &budgets.DescribeBudgetsOutput{}
	for b, l := range f.limits {
		bud := btypes.Budget{BudgetName: aws.String(b), BudgetLimit: &btypes.Spend{Amount: aws.String(l), Unit: aws.String("USD")}}
		if s := f.spends[b]; s != "" {
			bud.CalculatedSpend = &btypes.CalculatedSpend{
				ActualSpend: &btypes.Spend{Amount: aws.String(s), Unit: aws.String("USD")},
			}
		}
		out.Budgets = append(out.Budgets, bud)
	}
	return out, nil
}

func (f *fake) DescribeNotificationsForBudget(_ context.Context, in *budgets.DescribeNotificationsForBudgetInput, _ ...func(*budgets.Options)) (*budgets.DescribeNotificationsForBudgetOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := aws.ToString(in.BudgetName)
	if _, ok := f.limits[b]; !ok {
		return nil, &btypes.NotFoundException{}
	}
	out := &budgets.DescribeNotificationsForBudgetOutput{}
	for p := range f.notifs[b] {
		out.Notifications = append(out.Notifications, btypes.Notification{
			NotificationType:   btypes.NotificationTypeActual,
			ComparisonOperator: btypes.ComparisonOperatorGreaterThan,
			Threshold:          float64(p),
			// Real AWS Budgets omits ThresholdType when it is the default PERCENTAGE.
		})
	}
	return out, nil
}

func (f *fake) DescribeSubscribersForNotification(_ context.Context, in *budgets.DescribeSubscribersForNotificationInput, _ ...func(*budgets.Options)) (*budgets.DescribeSubscribersForNotificationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := aws.ToString(in.BudgetName)
	p := int(in.Notification.Threshold)
	return &budgets.DescribeSubscribersForNotificationOutput{Subscribers: f.notifs[b][p]}, nil
}

func (f *fake) ListRoles(_ context.Context, in *iam.ListRolesInput, _ ...func(*iam.Options)) (*iam.ListRolesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prefix := aws.ToString(in.PathPrefix)
	out := &iam.ListRolesOutput{}
	for _, r := range f.roles {
		if strings.HasPrefix(aws.ToString(r.Path), prefix) {
			out.Roles = append(out.Roles, r)
		}
	}
	return out, nil
}

func (f *fake) GetRole(_ context.Context, in *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.roles[aws.ToString(in.RoleName)]
	if !ok {
		return nil, &itypes.NoSuchEntityException{}
	}
	return &iam.GetRoleOutput{Role: &r}, nil
}

func (f *fake) ListRoleTags(_ context.Context, in *iam.ListRoleTagsInput, _ ...func(*iam.Options)) (*iam.ListRoleTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tags[aws.ToString(in.RoleName)]
	if !ok {
		return nil, &itypes.NoSuchEntityException{}
	}
	out := &iam.ListRoleTagsOutput{}
	for k, v := range t {
		out.Tags = append(out.Tags, itypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out, nil
}

func (f *fake) TagRole(_ context.Context, in *iam.TagRoleInput, _ ...func(*iam.Options)) (*iam.TagRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range in.Tags {
		f.tags[aws.ToString(in.RoleName)][aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return &iam.TagRoleOutput{}, nil
}

func (f *fake) UntagRole(_ context.Context, in *iam.UntagRoleInput, _ ...func(*iam.Options)) (*iam.UntagRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range in.TagKeys {
		delete(f.tags[aws.ToString(in.RoleName)], k)
	}
	return &iam.UntagRoleOutput{}, nil
}

func (f *fake) AttachRolePolicy(_ context.Context, in *iam.AttachRolePolicyInput, _ ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deny[aws.ToString(in.RoleName)] = true
	return &iam.AttachRolePolicyOutput{}, nil
}

// withIAMUser adds an IAM user to a user's pause action.
func (f *fake) withIAMUser(budget, user string) {
	d := f.actions[budget].Definition.IamActionDefinition
	d.Users = []string{user}
	f.deny["user/"+user] = f.actions[budget].Status == btypes.ActionStatusExecutionSuccess
}

func (f *fake) AttachUserPolicy(_ context.Context, in *iam.AttachUserPolicyInput, _ ...func(*iam.Options)) (*iam.AttachUserPolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deny["user/"+aws.ToString(in.UserName)] = true
	return &iam.AttachUserPolicyOutput{}, nil
}

func (f *fake) DetachUserPolicy(_ context.Context, in *iam.DetachUserPolicyInput, _ ...func(*iam.Options)) (*iam.DetachUserPolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deny["user/"+aws.ToString(in.UserName)] = false
	return &iam.DetachUserPolicyOutput{}, nil
}

func (f *fake) DetachRolePolicy(_ context.Context, in *iam.DetachRolePolicyInput, _ ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deny[aws.ToString(in.RoleName)] = false
	return &iam.DetachRolePolicyOutput{}, nil
}

const testID = "t"

var now = time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)

func manager(f *fake) *Manager {
	return &Manager{Budgets: f, IAM: f, Account: acct, ID: testID, Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
}

func TestPauseUnpauseByHand(t *testing.T) {
	f := newFake()
	f.user("erin", "erin@acme.com", btypes.ActionStatusStandby)
	m := manager(f)
	ctx := context.Background()
	if err := m.Pause(ctx, "bedrock-user-t-erin", []string{"erin.dev"}, "admin@acme.com", "key leak!"); err != nil {
		t.Fatal(err)
	}
	if !f.deny["user/erin.dev"] {
		t.Fatal("IAM user not paused")
	}
	s, _ := m.Status(ctx, "bedrock-user-t-erin", "bedrock-t-erin")
	if s.State != PausedByHand || s.Underlying != Armed || !f.deny["bedrock-user-t-erin"] || s.Reason != "key leak" {
		t.Fatalf("got %+v", s)
	}
	if got := s.Text(now); got != "PAUSED by hand (Nov 1: key leak)" {
		t.Fatalf("text %q", got)
	}
	r, err := m.Unpause(ctx, "bedrock-user-t-erin", "bedrock-t-erin", []string{"erin.dev"}, "admin@acme.com", "")
	if err != nil || r != RemovedManual || f.deny["bedrock-user-t-erin"] || f.deny["user/erin.dev"] {
		t.Fatalf("got %s %v deny=%v", r, err, f.deny["bedrock-user-t-erin"])
	}
	if f.tags["bedrock-user-t-erin"][TagUnpausedBy] != "admin@acme.com" {
		t.Fatal("unpause not recorded")
	}
	if r, _ := m.Unpause(ctx, "bedrock-user-t-erin", "bedrock-t-erin", nil, "x", ""); r != NotPaused {
		t.Fatalf("second unpause: %s", r)
	}
}

func TestUnpauseOverLimitTurnsOff(t *testing.T) {
	f := newFake()
	f.user("dave", "dave@acme.com", btypes.ActionStatusExecutionSuccess)
	f.withIAMUser("bedrock-t-dave", "dave.dev")
	m := manager(f)
	r, err := m.Unpause(context.Background(), "bedrock-user-t-dave", "bedrock-t-dave", []string{"dave.dev"}, "admin", "raised")
	if err != nil || r != TurnedOff || f.actions["bedrock-t-dave"].Status != btypes.ActionStatusReverseSuccess || f.deny["bedrock-user-t-dave"] || f.deny["user/dave.dev"] {
		t.Fatalf("got %s %v %+v", r, err, f.actions["bedrock-t-dave"].Status)
	}
}

func TestUnpauseHandOverAWSPauseKeepsDeny(t *testing.T) {
	f := newFake()
	f.user("dave", "dave@acme.com", btypes.ActionStatusExecutionSuccess)
	m := manager(f)
	ctx := context.Background()
	f.withIAMUser("bedrock-t-dave", "dave.dev")
	_ = m.Pause(ctx, "bedrock-user-t-dave", []string{"dave.dev"}, "admin", "x")
	r, err := m.Unpause(ctx, "bedrock-user-t-dave", "bedrock-t-dave", []string{"dave.dev"}, "admin", "")
	if err != nil || r != StillPausedByAWS || !f.deny["bedrock-user-t-dave"] || !f.deny["user/dave.dev"] {
		t.Fatalf("got %s %v", r, err)
	}
}

func TestMonthly(t *testing.T) {
	f := newFake()
	f.user("alice", "alice@acme.com", btypes.ActionStatusStandby)
	f.user("carol", "carol@acme.com", btypes.ActionStatusReverseSuccess)
	f.user("dave", "dave@acme.com", btypes.ActionStatusExecutionSuccess)
	f.user("erin", "erin@acme.com", btypes.ActionStatusExecutionSuccess)
	f.withIAMUser("bedrock-t-erin", "erin.dev")
	f.withIAMUser("bedrock-t-dave", "dave.dev")
	// Another setup in the account: its Lambda re-arms it, not this one.
	f.userIn("other", "dave", "dave@acme.com", btypes.ActionStatusExecutionSuccess)
	m := manager(f)
	ctx := context.Background()
	_ = m.Pause(ctx, "bedrock-user-t-erin", []string{"erin.dev"}, "admin", "key leak")
	var saved Snapshot
	var order []string
	res, err := m.Monthly(ctx, func(_ context.Context, s Snapshot) error {
		saved = s
		order = append(order, "save:"+itoa(len(f.executed)))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if order[0] != "save:0" {
		t.Fatal("snapshot must be saved before re-arming")
	}
	if saved.Month != "2026-10" || len(saved.Users) != 4 {
		t.Fatalf("snapshot %+v", saved)
	}
	d, _ := saved.Find("dave@acme.com")
	if d.State != Paused || d.TriggerUSD != 50 || d.PausedAt.IsZero() {
		t.Fatalf("dave %+v", d)
	}
	e, _ := saved.Find("erin@acme.com")
	if e.State != PausedByHand || e.Reason != "key leak" {
		t.Fatalf("erin %+v", e)
	}
	for _, b := range []string{"bedrock-t-alice", "bedrock-t-carol", "bedrock-t-dave", "bedrock-t-erin"} {
		if s := f.actions[b].Status; s != btypes.ActionStatusStandby {
			t.Errorf("%s: %s", b, s)
		}
	}
	if f.deny["bedrock-user-t-dave"] || f.deny["bedrock-user-t-carol"] {
		t.Error("dave and carol should be unpaused")
	}
	if !f.deny["bedrock-user-t-erin"] || !f.deny["user/erin.dev"] {
		t.Error("erin's pause by hand must stay, on her IAM user too")
	}
	if f.deny["user/dave.dev"] {
		t.Error("dave's IAM user should be unpaused")
	}
	if f.actions["bedrock-other-dave"].Status != btypes.ActionStatusExecutionSuccess || !f.deny["bedrock-user-other-dave"] {
		t.Error("another id's users must be left alone")
	}
	if _, ok := res.Done["bedrock-other-dave"]; ok || saved.ID != testID {
		t.Errorf("snapshot id %q, done %v", saved.ID, res.Done)
	}
	if res.Done["bedrock-t-alice"] != "unchanged (STANDBY)" {
		t.Errorf("alice: %s", res.Done["bedrock-t-alice"])
	}
}

func TestMonthlySaveFailureStillRearms(t *testing.T) {
	f := newFake()
	f.user("dave", "dave@acme.com", btypes.ActionStatusExecutionSuccess)
	_, err := manager(f).Monthly(context.Background(), func(context.Context, Snapshot) error { return errors.New("s3 down") })
	if err == nil || f.actions["bedrock-t-dave"].Status != btypes.ActionStatusStandby {
		t.Fatalf("err=%v status=%s", err, f.actions["bedrock-t-dave"].Status)
	}
}

func TestText(t *testing.T) {
	cases := map[State]string{Armed: "armed", Off: "off until Dec 1", NoAction: "no pause action"}
	for st, want := range cases {
		if got := (Status{State: st}).Text(now); got != want {
			t.Errorf("%s: %q", st, got)
		}
	}
	p := Status{State: Paused, PausedAt: time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)}
	if p.Text(now) != "PAUSED (Oct 6)" {
		t.Error(p.Text(now))
	}
}

func TestPreviousMonth(t *testing.T) {
	if got := PreviousMonth(time.Date(2026, 1, 1, 6, 0, 0, 0, time.UTC)); got != "2025-12" {
		t.Fatal(got)
	}
	if SnapshotKey("/bedrock-admin/snapshots/", "2025-12") != "bedrock-admin/snapshots/2025-12.json" {
		t.Fatal("key")
	}
}

func itoa(i int) string { return string(rune('0' + i)) }

func TestStatusForReusesAction(t *testing.T) {
	f := newFake()
	f.user("erin", "erin@acme.com", btypes.ActionStatusStandby)
	m := manager(f)
	ctx := context.Background()
	a, err := m.Action(ctx, "bedrock-t-erin")
	if err != nil || a == nil {
		t.Fatalf("Action: %v %v", a, err)
	}
	want, _ := m.Status(ctx, "bedrock-user-t-erin", "bedrock-t-erin")
	f.listed = 0
	got, err := m.StatusFor(ctx, "bedrock-user-t-erin", "bedrock-t-erin", a)
	if err != nil || got.State != want.State || got.ActionID != want.ActionID {
		t.Fatalf("got %+v %v, want %+v", got, err, want)
	}
	if f.listed != 0 {
		t.Fatalf("StatusFor listed the budget's actions %d times, want 0", f.listed)
	}
	if s, _ := m.StatusFor(ctx, "bedrock-user-t-erin", "bedrock-t-erin", nil); s.State != NoAction {
		t.Fatalf("nil action: got %s, want %s", s.State, NoAction)
	}
}
