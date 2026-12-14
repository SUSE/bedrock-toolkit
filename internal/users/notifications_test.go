package users

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/budgets"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/pause"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

type budgetHTTPFunc func(*http.Request) (*http.Response, error)

func (f budgetHTTPFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestApplyBudgetRecipients(t *testing.T) {
	type subscriberJSON struct{ Address, SubscriptionType string }
	type notifJSON struct {
		Notification struct{ Threshold float64 }
		Subscribers  []subscriberJSON
	}
	type request struct {
		Notification                             struct{ Threshold float64 }
		Subscribers                              []subscriberJSON
		NotificationsWithSubscribers             []notifJSON
		Subscriber, OldSubscriber, NewSubscriber subscriberJSON
	}
	const owner = "dave@acme.com"
	const extra = "ops@example.com"
	const old = "old@example.com"
	topic := policy.PauseTopicArn("us-east-1", "111122223333", "acme")
	cases := []struct {
		name         string
		alerts       []int
		extras, have []string
		change       Change
		want         []string
	}{
		{"owner only", []int{80}, nil, nil, Change{CreateBudget: true, SyncNotifications: true},
			[]string{"CreateBudget:80=EMAIL:" + owner + ";100=SNS:" + topic}},
		{"new budget with extra and merged threshold", []int{80, 100}, []string{extra}, nil, Change{CreateBudget: true, SyncNotifications: true},
			[]string{"CreateBudget:80=EMAIL:" + owner + ",EMAIL:" + extra + ";100=EMAIL:" + owner + ",EMAIL:" + extra + ",SNS:" + topic}},
		{"new alert", []int{80, 90}, []string{extra}, []string{owner, extra}, Change{SyncNotifications: true},
			[]string{"CreateNotification:90=EMAIL:" + owner + ",EMAIL:" + extra}},
		{"add recipient", []int{80}, []string{extra}, []string{owner}, Change{SyncNotifications: true},
			[]string{"CreateSubscriber:EMAIL:" + extra}},
		{"remove recipient", []int{80}, nil, []string{owner, extra}, Change{SyncNotifications: true},
			[]string{"DeleteSubscriber:EMAIL:" + extra}},
		{"replace last recipient", []int{80}, []string{extra}, []string{old}, Change{SyncNotifications: true},
			[]string{"UpdateSubscriber:EMAIL:" + old + ",EMAIL:" + owner, "CreateSubscriber:EMAIL:" + extra}},
		{"preserve matching recipient case while adding another", []int{80}, []string{extra}, []string{"DAVE@acme.com"}, Change{SyncNotifications: true},
			[]string{"CreateSubscriber:EMAIL:" + extra}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			client := budgets.New(budgets.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{},
				HTTPClient: budgetHTTPFunc(func(r *http.Request) (*http.Response, error) {
					op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AWSBudgetServiceGateway.")
					var in request
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
						return nil, err
					}
					fmtSubs := func(ss []subscriberJSON) string {
						var parts []string
						for _, s := range ss {
							parts = append(parts, s.SubscriptionType+":"+s.Address)
						}
						return strings.Join(parts, ",")
					}
					switch op {
					case "CreateBudget":
						var parts []string
						for _, n := range in.NotificationsWithSubscribers {
							b, _ := json.Marshal(int(n.Notification.Threshold))
							parts = append(parts, string(b)+"="+fmtSubs(n.Subscribers))
						}
						calls = append(calls, op+":"+strings.Join(parts, ";"))
					case "CreateNotification":
						b, _ := json.Marshal(int(in.Notification.Threshold))
						calls = append(calls, op+":"+string(b)+"="+fmtSubs(in.Subscribers))
					case "CreateSubscriber", "DeleteSubscriber":
						calls = append(calls, op+":"+fmtSubs([]subscriberJSON{in.Subscriber}))
					case "UpdateSubscriber":
						calls = append(calls, op+":"+fmtSubs([]subscriberJSON{in.OldSubscriber, in.NewSubscriber}))
					default:
						t.Fatalf("unexpected Budgets call %s", op)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				}),
			})
			e := Env{C: &awsx.Clients{Account: "111122223333", Budgets: client}, Cfg: &config.Config{ID: "acme", Region: "us-east-1"}, Pause: &pause.Manager{}}
			u := want(50, 100)
			u.AlertAtPercent = tc.alerts
			u.AdditionalNotifyEmails = tc.extras
			o := observed(50, 100, 0, pause.Armed)
			o.Alerts[80] = tc.have
			if err := e.apply(t.Context(), u, o, tc.change); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, tc.want) {
				t.Errorf("calls %v, want %v", calls, tc.want)
			}
		})
	}
}
