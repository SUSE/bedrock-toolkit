package admincli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bcmdataexports"
	ac "github.com/aws/aws-sdk-go-v2/service/bedrockagentcorecontrol"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/pause"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
	"github.com/SUSE/bedrock-toolkit/internal/users"
)

func TestNonEmailSubscribers(t *testing.T) {
	const owner = "owner@example.com"
	const topic = "arn:aws:sns:us-east-1:111122223333:budget-alerts"
	const b = "bedrock-test-user"
	for _, tc := range []struct {
		name  string
		state users.Observed
		want  []string
	}{
		{"emails only", users.Observed{ActionSubscribers: []string{owner}, Alerts: map[int][]string{80: {owner}, 90: {"lead@example.com"}}}, nil},
		{"no subscribers", users.Observed{}, nil},
		{"SNS action", users.Observed{ActionExists: true, ActionSubscribers: []string{topic}}, []string{b + ": " + topic}},
		{"mixed action", users.Observed{ActionExists: true, ActionSubscribers: []string{owner, topic}}, []string{b + ": " + topic}},
		{"SNS alert with action", users.Observed{ActionExists: true, ActionSubscribers: []string{owner}, Alerts: map[int][]string{80: {owner, topic}}}, []string{b + ": " + topic}},
		{"SNS later alert without action", users.Observed{Alerts: map[int][]string{80: {owner}, 90: {topic}}}, []string{b + ": " + topic}},
		{"same topic everywhere listed once", users.Observed{ActionSubscribers: []string{topic}, Alerts: map[int][]string{80: {topic}, 90: {topic}}}, []string{b + ": " + topic}},
		{"invalid address", users.Observed{ActionSubscribers: []string{"not-an-email"}}, []string{b + ": not-an-email"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nonEmailSubscribers(tc.state, b); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMixedRecipients(t *testing.T) {
	const a, b = "a@example.com", "b@example.com"
	for _, tc := range []struct {
		name  string
		state users.Observed
		mixed bool
	}{
		{"same everywhere, any order and case", users.Observed{ActionExists: true, ActionSubscribers: []string{a, b}, Alerts: map[int][]string{80: {"B@example.com", a}, 90: {a, b}}}, false},
		{"no action, alerts match", users.Observed{Alerts: map[int][]string{80: {a}, 90: {a}}}, false},
		{"nothing", users.Observed{}, false},
		{"alert has an extra address", users.Observed{ActionExists: true, ActionSubscribers: []string{a}, Alerts: map[int][]string{80: {a}, 90: {a, b}}}, true},
		{"alerts differ without action", users.Observed{Alerts: map[int][]string{80: {a}, 90: {b}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mixedRecipients(tc.state, "bedrock-test-user")
			if (got != "") != tc.mixed || (tc.mixed && !strings.Contains(got, "bedrock-test-user")) {
				t.Fatalf("got %q, want mixed=%v", got, tc.mixed)
			}
		})
	}
}

func TestExportNotifyDefaults(t *testing.T) {
	defaults := []string{"ops@example.com", "finance@example.com"}
	found := []exportedUser{
		{r: config.Resolved{Email: "alice@example.com", Name: "alice"}, limit: 50, pause: 100, alerts: []int{80}, notify: "alice@example.com", emails: []string{"alice@example.com", "OPS@example.com", "finance@example.com"}},
		{r: config.Resolved{Email: "bob@example.com", Name: "bob"}, limit: 50, pause: 100, alerts: []int{80}, notify: "Ops@example.com", emails: []string{"Ops@example.com"}},
	}
	got := exportNotifyDefaults(defaults, found)
	if !slices.Equal(got, []string{"ops@example.com"}) {
		t.Fatalf("defaults = %v, want shared ops address", got)
	}
	if !slices.Equal(defaults, []string{"ops@example.com", "finance@example.com"}) {
		t.Fatalf("original defaults modified: %v", defaults)
	}
	if got := exportNotifyDefaults(defaults, nil); !slices.Equal(got, defaults) {
		t.Fatalf("no users: defaults = %v", got)
	}

	cfg := config.Config{ID: "acme", Defaults: config.Defaults{AdditionalNotifyEmails: got}}
	cfg.ApplyDefaults()
	alice := exportConfigUser(&cfg, found[0], "")
	bob := exportConfigUser(&cfg, found[1], "")
	if !slices.Equal(alice.AdditionalNotifyEmails, []string{"finance@example.com"}) {
		t.Fatalf("Alice's exported additional emails = %v", alice.AdditionalNotifyEmails)
	}
	if len(bob.AdditionalNotifyEmails) != 0 || bob.Notify != "Ops@example.com" {
		t.Fatalf("Bob's exported recipients = %+v", bob)
	}
	u := cfg.ResolveUser(alice)
	o := users.Observed{
		RoleExists: true, RoleID: "acme", BudgetExists: true, BudgetID: "acme", Limit: 50, FilterOK: true,
		Alerts: map[int][]string{80: {"alice@example.com", "OPS@example.com", "finance@example.com"}}, ActionExists: true,
		ActionShapeOK: true, ActionThreshold: 100, ActionSubscribers: []string{"alice@example.com", "OPS@example.com", "finance@example.com"},
		Pause: pause.Status{State: pause.Armed},
	}
	if change := users.Diff(u, o, cfg.ID, time.Time{}); change.Op != plan.OK {
		t.Fatalf("case-only difference caused drift after export: %+v", change)
	}
	u = cfg.ResolveUser(bob)
	o.Alerts[80] = []string{"Ops@example.com"}
	o.ActionSubscribers = []string{"Ops@example.com"}
	if change := users.Diff(u, o, cfg.ID, time.Time{}); change.Op != plan.OK {
		t.Fatalf("primary matching default caused drift after export: %+v", change)
	}
}

func TestExportNotify(t *testing.T) {
	const owner = "owner@example.com"
	const lead = "lead@example.com"
	const ops = "ops@example.com"
	for _, tc := range []struct {
		name       string
		emails     []string
		configured string
		want       string
	}{
		{"configured primary", []string{ops, owner, lead}, lead, lead},
		{"configured primary with different case", []string{ops, "LEAD@example.com"}, lead, "LEAD@example.com"},
		{"owner without config", []string{ops, owner}, "", owner},
		{"owner with different case", []string{ops, "OWNER@example.com"}, "", "OWNER@example.com"},
		{"owner absent", []string{lead, ops}, owner, lead},
		{"no observed recipients", nil, lead, owner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := exportNotify(tc.emails, tc.configured, owner); got != tc.want {
				t.Errorf("primary recipient = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDeployedSettingsExportPlanRoundTrip checks that deployedSettings preserves both report:
// (even when cost_export is shared via shared_with) and web_search (including exclude_domains),
// and that the marshalled config round-trips cleanly with no invoke-policy drift.
func TestDeployedSettingsExportPlanRoundTrip(t *testing.T) {
	const (
		acct   = "111122223333"
		region = "us-east-1"
		id     = "acme"
		gwID   = "gw-1234567890"
		gwArn  = "arn:aws:bedrock-agentcore:us-east-1:111122223333:gateway/" + gwID
		tgtID  = "tgt-1234567890"
	)
	reportSetup, _ := json.Marshal(map[string]any{
		"bucket":         "bedrock-reports-111122223333",
		"bucket_region":  "us-east-1",
		"include_emails": false,
		"web_search":     true,
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		// bcmdataexports.ListExports (JSON-RPC)
		case r.Header.Get("X-Amz-Target") == "AWSBillingAndCostManagementDataExports.ListExports":
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			_, _ = w.Write([]byte(`{"Exports":[]}`))
		// lambda.GetFunctionConfiguration
		case strings.HasPrefix(r.URL.Path, "/2015-03-31/functions/") && strings.HasSuffix(r.URL.Path, "/configuration"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Environment": map[string]any{
					"Variables": map[string]string{
						account.EnvSnapshotBucket: "bedrock-cur-111122223333-shared",
						account.EnvSnapshotPrefix: "snapshots/acme",
						account.EnvExportPrefix:   "bedrock-cur",
						account.EnvReportSetup:    string(reportSetup),
					},
				},
			})
		// s3.GetBucketLocation
		case r.URL.Query().Has("location"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`))
		// s3.GetBucketTagging
		case r.URL.Query().Has("tagging"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<Tagging><TagSet><Tag><Key>` + policy.IDTag + `</Key><Value>shared</Value></Tag></TagSet></Tagging>`))
		// bedrockagentcorecontrol.ListGateways
		case r.Method == http.MethodGet && r.URL.Path == "/gateways/":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"gatewayId": gwID, "name": policy.WebSearchGateway(id), "status": "READY"}},
			})
		// bedrockagentcorecontrol.GetGateway
		case r.Method == http.MethodGet && r.URL.Path == "/gateways/"+gwID+"/":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"gatewayId":      gwID,
				"gatewayArn":     gwArn,
				"gatewayUrl":     "https://" + gwID + ".gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp",
				"roleArn":        "arn:aws:iam::111122223333:role/bedrock/" + policy.WebSearchRole(id),
				"authorizerType": "AWS_IAM",
				"status":         "READY",
			})
		// bedrockagentcorecontrol.ListTagsForResource
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/tags/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tags": map[string]string{policy.IDTag: id},
			})
		// bedrockagentcorecontrol.ListGatewayTargets
		case r.Method == http.MethodGet && r.URL.Path == "/gateways/"+gwID+"/targets/":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"targetId": tgtID, "name": policy.WebSearchTarget, "status": "READY"}},
			})
		// bedrockagentcorecontrol.GetGatewayTarget
		case r.Method == http.MethodGet && r.URL.Path == "/gateways/"+gwID+"/targets/"+tgtID+"/":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"targetId": tgtID,
				"name":     policy.WebSearchTarget,
				"status":   "READY",
				"targetConfiguration": map[string]any{
					"mcp": map[string]any{
						"connector": map[string]any{
							"source": map[string]any{
								"connectorId": policy.WebSearchConnector,
								"version":     policy.WebSearchConnectorVersion,
							},
							"configurations": []map[string]any{{
								"name": "WebSearch",
								"parameterValues": map[string]any{
									"domainFilter": map[string]any{
										"exclude": []string{"corp.example", "alpha.example"},
									},
								},
							}},
						},
					},
				},
				"credentialProviderConfigurations": []map[string]any{{"credentialProviderType": "GATEWAY_IAM_ROLE"}},
			})
		default:
			t.Errorf("unexpected AWS mock request: %s %s (target=%q, query=%q)", r.Method, r.URL.Path, r.Header.Get("X-Amz-Target"), r.URL.RawQuery)
			http.Error(w, "unhandled", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	awscfg := aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
		HTTPClient:  srv.Client(),
	}
	clients := &awsx.Clients{
		Account: acct,
		Region:  region,
		Exports: bcmdataexports.NewFromConfig(awscfg, func(o *bcmdataexports.Options) { o.BaseEndpoint = aws.String(srv.URL) }),
		Lambda:  lambda.NewFromConfig(awscfg, func(o *lambda.Options) { o.BaseEndpoint = aws.String(srv.URL) }),
		S3: s3.NewFromConfig(awscfg, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(srv.URL)
			o.UsePathStyle = true
		}),
		AgentCore: ac.NewFromConfig(awscfg, func(o *ac.Options) { o.BaseEndpoint = aws.String(srv.URL) }),
	}

	cfg := &config.Config{
		ID:      id,
		Account: acct,
		Region:  region,
		Product: "claude-code",
		Models:  []string{"us.anthropic.claude-sonnet-4-6"},
		Users:   []config.User{{Email: "alice@example.com"}},
	}

	if err := deployedSettings(context.Background(), clients, cfg); err != nil {
		t.Fatalf("deployedSettings: %v", err)
	}
	cfg.ApplyDefaults()
	if cfg.CostExport.SharedWith != "shared" {
		t.Fatalf("CostExport.SharedWith = %q, want %q", cfg.CostExport.SharedWith, "shared")
	}
	if cfg.Report.Bucket != "bedrock-reports-111122223333" || cfg.Report.Region != "us-east-1" || cfg.Report.Emails() {
		t.Fatalf("Report = %+v, want bucket/region with include_emails=false", cfg.Report)
	}
	if !cfg.WebSearch.Enabled || !slices.Equal(cfg.WebSearch.ExcludeDomains, []string{"alpha.example", "corp.example"}) {
		t.Fatalf("WebSearch = %+v, want enabled with sorted exclude_domains", cfg.WebSearch)
	}

	// Round-trip through YAML marshal/parse and verify invoke policy matches live deployed state.
	raw, err := config.Marshal(cfg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	p := filepath.Join(t.TempDir(), "bedrock.yaml")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	parsed, err := config.Parse(p)
	if err != nil {
		t.Fatalf("Parse round-trip: %v", err)
	}
	if !parsed.Report.Enabled() || parsed.Report.Emails() {
		t.Fatalf("round-trip Report = %+v", parsed.Report)
	}
	if !parsed.WebSearch.Enabled || !slices.Equal(parsed.WebSearch.ExcludeDomains, []string{"alpha.example", "corp.example"}) {
		t.Fatalf("round-trip WebSearch = %+v", parsed.WebSearch)
	}
	wsRegion := ""
	if parsed.WebSearch.Enabled {
		wsRegion = parsed.Region
	}
	wantPolicy := policy.UserInvoke(acct, id, "bedrock-user-acme-alice", "bedrock-acme-alice", parsed.CostExport.Bucket, wsRegion, parsed.Models)
	livePolicy := policy.UserInvoke(acct, id, "bedrock-user-acme-alice", "bedrock-acme-alice", cfg.CostExport.Bucket, region, cfg.Models)
	if wantPolicy != livePolicy {
		t.Fatalf("round-trip invoke policy drifted from live web_search=true state")
	}
}

func TestAccountConflicts(t *testing.T) {
	p := &plan.Plan{Items: []*plan.Item{
		{Section: "account", Step: "1.1", Target: "cost export bucket bedrock-cur-111122223333-old", Op: plan.Conflict},
		{Section: "account", Step: "1.1", Target: "cost export bedrock-cur-old", Op: plan.Conflict},
		{Section: "account", Step: "1.4", Target: "Lambda bedrock-monthly-unpause-acme", Op: plan.Create},
		{Section: "users", Target: "alice@example.com", Op: plan.Conflict},
	}}
	got := accountConflicts(p)
	want := []string{
		"Step 1.1 cost export bucket bedrock-cur-111122223333-old",
		"Step 1.1 cost export bedrock-cur-old",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("accountConflicts = %v, want %v", got, want)
	}
}
