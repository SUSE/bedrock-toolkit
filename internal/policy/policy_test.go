package policy

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestEqualIgnoresFormatting(t *testing.T) {
	a := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["b","a"],"Resource":["x"]}]}`
	b := url.QueryEscape(`{"Statement":{"Resource":"x","Action":["a","b"],"Effect":"Allow"},"Version":"2012-10-17"}`)
	if !Equal(a, b) {
		t.Fatal("want equal")
	}
	if Equal(a, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":["a","b"],"Resource":"x"}]}`) {
		t.Fatal("want different")
	}
}

func TestHasBlock(t *testing.T) {
	if !HasBlock(Block([]string{"BedrockAdmin", "AWSAdministratorAccess"})) {
		t.Fatal("block policy must contain the block")
	}
	if !HasBlock(`{"Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"},{"Effect":"Deny","Action":"bedrock:*","Resource":"*"}]}`) {
		t.Fatal("bedrock:* deny covers it")
	}
	if HasBlock(`{"Statement":{"Effect":"Deny","Action":["bedrock:InvokeModel"],"Resource":"*"}}`) {
		t.Fatal("partial deny is not the block")
	}
}

func TestAllowsAssume(t *testing.T) {
	if !AllowsAssumePersonalRole(AssumePersonalRoles()) {
		t.Fatal("want allowed")
	}
	if AllowsAssumePersonalRole(`{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Resource":"arn:aws:iam::1:role/other"}}`) {
		t.Fatal("want not allowed")
	}
}

func TestUserReadsOwnUsageOnly(t *testing.T) {
	off := UserInvoke("123456789012", "t", "bedrock-user-t-a", "b", "", "", nil)
	if strings.Contains(off, "s3:") {
		t.Fatalf("no bucket, no S3: %s", off)
	}
	on := UserInvoke("123456789012", "t", "bedrock-user-t-a", "b", "bkt", "", nil)
	for _, want := range []string{`"arn:aws:s3:::bkt/bedrock-admin/usage/t/bedrock-user-t-a/*"`, `"arn:aws:s3:::bkt"`, "s3:GetBucketLocation"} {
		if !strings.Contains(on, want) {
			t.Fatalf("%s missing: %s", want, on)
		}
	}
	if strings.Contains(on, "usage/t/*") ||
		!strings.Contains(on, `"Action":"s3:ListBucket","Condition":{"StringLike":{"s3:prefix":"bedrock-admin/usage/t/bedrock-user-t-a/*"}}`) {
		t.Fatalf("must not read or list other users' files: %s", on)
	}
}

func TestWebSearchPolicies(t *testing.T) {
	off, on := UserInvoke("123456789012", "t", "bedrock-user-t-a", "bedrock-t-a", "", "", nil), UserInvoke("123456789012", "t", "bedrock-user-t-a", "bedrock-t-a", "", "us-east-1", nil)
	if strings.Contains(off, "bedrock-agentcore") {
		t.Fatalf("web search off must not allow gateways: %s", off)
	}
	for _, want := range []string{`"arn:aws:budgets::123456789012:budget/bedrock-t-a"`, `"arn:aws:budgets::123456789012:budget/bedrock-t-a/action/*"`,
		"budgets:ViewBudget", `"arn:aws:iam::123456789012:role/bedrock-users/t/bedrock-user-t-a"`, "iam:ListRoleTags"} {
		if !strings.Contains(off, want) {
			t.Fatalf("self-read %s missing: %s", want, off)
		}
	}
	if !strings.Contains(off, "budgets:DescribeNotificationsForBudget") || !strings.Contains(off, "budgets:DescribeSubscribersForNotification") {
		t.Fatalf("user budget notification read missing: %s", off)
	}
	tp := PauseTopicPolicy(PauseTopicArn("us-east-1", "123456789012", "t"), "123456789012", "t")
	for _, want := range []string{"budgets.amazonaws.com", "sns:Publish", `"aws:SourceAccount":"123456789012"`, `"arn:aws:budgets::123456789012:budget/bedrock-t-*"`, PauseTopicArn("us-east-1", "123456789012", "t")} {
		if !strings.Contains(tp, want) {
			t.Fatalf("PauseTopicPolicy missing %s: %s", want, tp)
		}
	}
	if got := UserTrustIAMUser(UserTrust("123456789012", "a@b.com", "alice.dev")); got != "alice.dev" {
		t.Fatalf("UserTrustIAMUser = %q, want alice.dev", got)
	}
	if got := UserTrustIAMUser(UserTrust("123456789012", "a@b.com", "")); got != "" {
		t.Fatalf("UserTrustIAMUser without IAM user = %q", got)
	}
	lp := LambdaPermissions("us-east-1", "123456789012", "t", "bkt", "bedrock-admin/snapshots/", "bedrock-admin/cur", "")
	for _, want := range []string{"iam:ListRoles", "iam:TagRole", "iam:UntagRole", "iam:AttachRolePolicy", "iam:DetachRolePolicy", "budgets:DescribeNotificationsForBudget"} {
		if !strings.Contains(lp, want) {
			t.Fatalf("LambdaPermissions missing %s: %s", want, lp)
		}
	}
	if !strings.Contains(on, `"arn:aws:bedrock-agentcore:us-east-1:123456789012:gateway/bedrock-web-search-t-*"`) || !strings.Contains(on, "bedrock-agentcore:ListGateways") || !strings.Contains(on, "bedrock-agentcore:GetGateway") {
		t.Fatalf("web search on: %s", on)
	}
	if !slices.Contains(DenyActions, "bedrock-agentcore:InvokeGateway") || !strings.Contains(Deny(), "bedrock-agentcore:InvokeGateway") {
		t.Fatal("a pause must stop web search")
	}
	trust := WebSearchGatewayTrust("eu-west-1", "123456789012", "t")
	if !strings.Contains(trust, "bedrock-agentcore.amazonaws.com") || !strings.Contains(trust, "arn:aws:bedrock-agentcore:eu-west-1:123456789012:gateway/bedrock-web-search-t-*") {
		t.Fatalf("trust: %s", trust)
	}
	perms := WebSearchGatewayPermissions("eu-west-1", "123456789012", "t")
	if !strings.Contains(perms, "arn:aws:bedrock-agentcore:eu-west-1:aws:tool/web-search.v1") || strings.Contains(perms, "bedrock:") {
		t.Fatalf("permissions: %s", perms)
	}
}

func TestUserInvokeModels(t *testing.T) {
	any := UserInvoke("123456789012", "t", "r", "b", "", "", nil)
	if !strings.Contains(any, "foundation-model/anthropic.claude-*") || !strings.Contains(any, "DenyUnapprovedFableModels") {
		t.Fatalf("no models must allow any Claude model: %s", any)
	}
	if m, err := ListedModels(any); err != nil || m != nil {
		t.Fatalf("ListedModels(any) = %v, %v", m, err)
	}
	models := []string{"us.anthropic.claude-haiku-5-5", "anthropic.claude-opus-5-5"}
	listed := UserInvoke("123456789012", "t", "r", "b", "", "", models)
	for _, want := range []string{`"arn:aws:bedrock:*:123456789012:inference-profile/us.anthropic.claude-haiku-5-5"`,
		`"arn:aws:bedrock:*::foundation-model/anthropic.claude-haiku-5-5"`, `"arn:aws:bedrock:*::foundation-model/anthropic.claude-opus-5-5"`,
		"DenyUnapprovedFableModels"} {
		if !strings.Contains(listed, want) {
			t.Fatalf("%s missing: %s", want, listed)
		}
	}
	if strings.Contains(listed, "anthropic.claude-*\"") || strings.Contains(listed, "inference-profile/anthropic.claude-opus") {
		t.Fatalf("listed models must not allow others: %s", listed)
	}
	got, err := ListedModels(listed)
	if err != nil || !slices.Equal(got, models) {
		t.Fatalf("ListedModels = %v, %v", got, err)
	}
}

func TestAllowedModel(t *testing.T) {
	for m, want := range map[string]bool{
		"us.anthropic.claude-opus-5-5": true, "anthropic.claude-haiku-5-5": true,
		"global.anthropic.claude-fable-5": false, "anthropic.claude-fable": false,
		// Any OpenAI model with any inference profile prefix or foundation model ID.
		"us.openai.gpt-6.3-astra": true, "us.openai.gpt-6.2-sol": true,
		"us.openai.gpt-6.1-sol": true, "us.openai.gpt-6.1-terra": true, "us.openai.gpt-6-luna": true,
		"us.openai.gpt-6.2-astra": true, "global.openai.gpt-5.5": true,
		"eu.openai.gpt-6-luna": true, "openai.gpt-oss-120b-1:0": true,
		"foo.openai.gpt-6-luna": false,
		// Partner models: any prefix or none, but only the versions in models.toml.
		"us.amazon.ergo-1.0": true, "us.moonshotai.kimi-k3.1": true, "us.xai.grok-4.7": true,
		"us.zai.glm-5.3": true, "us.zai.glm-5.4": true,
		"xai.grok-4.7": true, "global.xai.grok-4.7": true, "eu.zai.glm-5.3": true, "eu.zai.glm-5.4": true,
		"apac.amazon.ergo-1.0": true,
		"us.xai.grok-4.6":      false, "global.moonshotai.kimi-k3": false,
		"us.amazon.nova-pro-v1:0": false, "us.meta.llama3-3-70b-instruct-v1:0": false,
	} {
		if AllowedModel(m) != want {
			t.Errorf("AllowedModel(%s) = %v, want %v", m, !want, want)
		}
	}
	for m, want := range map[string]bool{
		"us.openai.gpt-6.3-astra": true, "global.openai.gpt-5.5": true, "openai.gpt-oss-120b-1:0": true,
		"us.anthropic.claude-opus-5-5": false, "foo.openai.gpt-6-luna": false, "us.xai.grok-4.7": false,
	} {
		if IsOpenAI(m) != want {
			t.Errorf("IsOpenAI(%s) = %v, want %v", m, !want, want)
		}
	}
}

func TestUserInvokePartnerModels(t *testing.T) {
	any := UserInvoke("123456789012", "t", "r", "b", "", "", nil)
	for _, want := range []string{
		OpenAIModelsSid,
		`"arn:aws:bedrock:*::foundation-model/openai.*"`,
		`"arn:aws:bedrock:*:123456789012:inference-profile/*openai.*"`,
	} {
		if !strings.Contains(any, want) {
			t.Fatalf("no models must allow OpenAI (%s): %s", want, any)
		}
	}
	for _, m := range PartnerModels() {
		fm := FoundationModelID(m)
		for _, want := range []string{`"arn:aws:bedrock:*::foundation-model/` + fm + `"`,
			`"arn:aws:bedrock:*:123456789012:inference-profile/*` + fm + `"`} {
			if !strings.Contains(any, want) {
				t.Fatalf("no models must allow %s: %s", want, any)
			}
		}
	}
	if strings.Contains(any, "InferenceProfileArn") || strings.Contains(any, "us-*") || !strings.Contains(any, PartnerModelsSid) {
		t.Fatalf("partner models must be allowed like Claude, in any region: %s", any)
	}
	models := []string{"us.anthropic.claude-haiku-5-5", "global.openai.gpt-6.2-sol", "global.xai.grok-4.7", "openai.gpt-oss-120b-1:0", "zai.glm-5.3"}
	listed := UserInvoke("123456789012", "t", "r", "b", "", "", models)
	for _, want := range []string{
		`"arn:aws:bedrock:*:123456789012:inference-profile/global.openai.gpt-6.2-sol"`,
		`"arn:aws:bedrock:*::foundation-model/openai.gpt-6.2-sol"`,
		`"arn:aws:bedrock:*::foundation-model/openai.gpt-oss-120b-1:0"`,
		`"arn:aws:bedrock:*:123456789012:inference-profile/global.xai.grok-4.7"`,
		`"arn:aws:bedrock:*::foundation-model/xai.grok-4.7"`, `"arn:aws:bedrock:*::foundation-model/zai.glm-5.3"`,
	} {
		if !strings.Contains(listed, want) {
			t.Fatalf("%s missing: %s", want, listed)
		}
	}
	if strings.Contains(listed, "kimi") || strings.Contains(listed, "InferenceProfileArn") ||
		strings.Contains(listed, OpenAIModelsSid) || strings.Contains(listed, PartnerModelsSid) {
		t.Fatalf("listed models must allow only the listed models: %s", listed)
	}
	if got, err := ListedModels(listed); err != nil || !slices.Equal(got, models) {
		t.Fatalf("ListedModels = %v, %v", got, err)
	}
}

func TestUserInvokeDefaultProject(t *testing.T) {
	for _, models := range [][]string{nil, {"us.openai.gpt-6.2-sol"}} {
		p := UserInvoke("123456789012", "t", "r", "b", "", "", models)
		want := `{"Action":["bedrock:InvokeModel","bedrock:InvokeModelWithResponseStream"],"Effect":"Allow",` +
			`"Resource":"arn:aws:bedrock:*:123456789012:project/default","Sid":"InvokeDefaultProject"}`
		if !strings.Contains(p, want) {
			t.Errorf("models %v: the Responses API needs the default project: %s", models, p)
		}
		if got, err := ListedModels(p); err != nil || !slices.Equal(got, models) {
			t.Errorf("ListedModels = %v, %v, want %v", got, err, models)
		}
	}
}

func TestNames(t *testing.T) {
	id := strings.Repeat("x", 20)
	for _, n := range []string{DenyPolicyName(id), BudgetActionsRole(id), PauseTopicName(id), LambdaRole(id), SchedulerRole(id), WebSearchRole(id),
		UserRoleName(id, strings.Repeat("n", 30))} {
		if len(n) > 64 {
			t.Errorf("%s: %d characters, IAM allows 64", n, len(n))
		}
	}
	if b := BucketName("123456789012", id); len(b) > 63 {
		t.Errorf("%s: %d characters, S3 allows 63", b, len(b))
	}
	if UserRoleArn("1", "acme", "bedrock-user-acme-bob") != "arn:aws:iam::1:role/bedrock-users/acme/bedrock-user-acme-bob" {
		t.Error(UserRoleArn("1", "acme", "bedrock-user-acme-bob"))
	}
	if RoleForBudget("bedrock-acme-bob") != "bedrock-user-acme-bob" || BudgetForRole("bedrock-user-acme-bob") != "bedrock-acme-bob" {
		t.Error("role and budget must map to each other")
	}
	for role, want := range map[string][3]string{
		"bedrock-user-acme-bob.smith": {"acme", "bob.smith", "ok"},
		"bedrock-user-acme-a-b":       {"acme", "a-b", "ok"},
		"bedrock-user-acme":           {},
		"bedrock-budget-actions-acme": {},
	} {
		id, name, ok := SplitUserRole(role)
		if got := [3]string{id, name, map[bool]string{true: "ok"}[ok]}; got != want {
			t.Errorf("SplitUserRole(%s) = %v, want %v", role, got, want)
		}
	}
}

func TestUserTrustIAMUser(t *testing.T) {
	sso := Decode(UserTrust("123456789012", "a@x.io", ""))
	if strings.Contains(sso, "aws:username") || strings.Contains(sso, "IAMUser") {
		t.Fatalf("SSO-only trust must not admit IAM users: %s", sso)
	}
	both := UserTrust("123456789012", "a@x.io", "a.dev")
	for _, want := range []string{`"aws:username":"a.dev"`, `"aws:PrincipalType":"User"`, `"Sid":"IAMUser"`, "AWSReservedSSO_"} {
		if !strings.Contains(both, want) {
			t.Errorf("want %s in %s", want, both)
		}
	}
	if strings.Count(both, `"sts:RoleSessionName":"a@x.io"`) != 2 {
		t.Errorf("both statements must pin the session name to the email: %s", both)
	}
}

func TestIAMUsersPolicy(t *testing.T) {
	p := IAMUsers("123456789012", "t")
	if !HasBlock(p) {
		t.Fatalf("no block: %s", p)
	}
	if !strings.Contains(p, UserRolesArn("123456789012", "t")) || !strings.Contains(p, "user/${aws:username}") {
		t.Fatalf("got %s", p)
	}
	if IAMUsersPolicyName("t") != "bedrock-iam-users-t" || IAMUsersPolicyArn("1", "t") != "arn:aws:iam::1:policy"+Path+"bedrock-iam-users-t" {
		t.Fatalf("names %s %s", IAMUsersPolicyName("t"), IAMUsersPolicyArn("1", "t"))
	}
}

func TestLambdaPermissionsReport(t *testing.T) {
	off := LambdaPermissions("us-east-1", "123456789012", "x", "b", "snap", "cur/bedrock-cur-x", "")
	if strings.Contains(off, "CentralReport") || strings.Contains(off, "ReadConfigSnapshot") {
		t.Fatalf("report statements without a bucket:\n%s", off)
	}
	for _, want := range []string{`"arn:aws:s3:::b/cur/bedrock-cur-x/*"`, `"s3:prefix":"cur/bedrock-cur-x/*"`, `"arn:aws:s3:::b/bedrock-admin/usage/x/*"`} {
		if !strings.Contains(off, want) {
			t.Errorf("lacks %s:\n%s", want, off)
		}
	}
	on := LambdaPermissions("us-east-1", "123456789012", "x", "b", "snap", "cur/bedrock-cur-x", "central")
	if !strings.Contains(on, `"arn:aws:s3:::central/123456789012/*"`) || !strings.Contains(on, "iam:GetRole") {
		t.Fatalf("report statement:\n%s", on)
	}
	if !strings.Contains(on, `"Sid":"ReadConfigSnapshot"`) || !strings.Contains(on, `"arn:aws:s3:::b/snap/config.json"`) {
		t.Fatalf("ReadConfigSnapshot statement missing or wrong:\n%s", on)
	}
	if !AllowsCentralReportPut(on, "central", "123456789012") {
		t.Fatal("AllowsCentralReportPut should allow LambdaPermissions with report bucket")
	}
	if AllowsCentralReportPut(off, "central", "123456789012") {
		t.Fatal("AllowsCentralReportPut should reject LambdaPermissions without report bucket")
	}
	if AllowsCentralReportPut(on, "other-bucket", "123456789012") {
		t.Fatal("AllowsCentralReportPut should reject another bucket")
	}
	if AllowsCentralReportPut(on, "central", "999999999999") {
		t.Fatal("AllowsCentralReportPut should reject another account")
	}
	denied := `{"Version":"2012-10-17","Statement":[` +
		`{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::central/123456789012/*"},` +
		`{"Effect":"Deny","Action":"s3:PutObject","Resource":"arn:aws:s3:::central/123456789012/*"}]}`
	if AllowsCentralReportPut(denied, "central", "123456789012") {
		t.Fatal("AllowsCentralReportPut should respect explicit Deny")
	}
}

func TestReportBucketPolicy(t *testing.T) {
	org := ReportBucketPolicy("central", "999999999999", "o-abcdefghij", nil)
	for _, want := range []string{`"aws:PrincipalOrgID":"o-abcdefghij"`, `"arn:aws:s3:::central/${aws:PrincipalAccount}/*"`,
		`"aws:SecureTransport":"false"`, `"Principal":"*"`,
		`"s3:DataAccessPointAccount":"999999999999"`, `"Sid":"` + DelegateToAccessPointsSid + `"`} {
		if !strings.Contains(org, want) {
			t.Errorf("org policy lacks %s:\n%s", want, org)
		}
	}
	// The setups only write their own prefix; every read is delegated to the owner's access points.
	var d struct {
		Statement []struct {
			Sid       string
			Effect    string
			Action    any
			Resource  any
			Condition map[string]map[string]any
		}
	}
	if err := json.Unmarshal([]byte(org), &d); err != nil {
		t.Fatal(err)
	}
	for _, st := range d.Statement {
		if st.Effect != "Allow" {
			continue
		}
		switch {
		case st.Condition["StringEquals"]["aws:PrincipalOrgID"] != nil:
			if st.Action != "s3:PutObject" || st.Resource != "arn:aws:s3:::central/${aws:PrincipalAccount}/*" {
				t.Errorf("%s gives the setups more than writing their own prefix: %v %v", st.Sid, st.Action, st.Resource)
			}
		case st.Condition["StringEquals"]["s3:DataAccessPointAccount"] == nil:
			t.Errorf("%s isn't limited to the organization or the access points", st.Sid)
		}
	}
	acc := ReportBucketPolicy("central", "999999999999", "", []string{"111111111111", "222222222222"})
	if !strings.Contains(acc, `"AWS":["arn:aws:iam::111111111111:root","arn:aws:iam::222222222222:root"]`) || strings.Contains(acc, "PrincipalOrgID") {
		t.Errorf("accounts policy:\n%s", acc)
	}
}

func TestGroupAccessPointPolicy(t *testing.T) {
	ap := AccessPointARN("eu-west-1", "999999999999", "bedrock-team-a")
	if ap != "arn:aws:s3:eu-west-1:999999999999:accesspoint/bedrock-team-a" {
		t.Fatal(ap)
	}
	if p := GroupAccessPointPolicy(ap, nil, []string{"x/*"}, nil); strings.Contains(p, "Allow") || !strings.Contains(p, `"NotResource":["`+ap+`/object/x/*"]`) ||
		!strings.Contains(p, `"Sid":"DenyListsOutsideTheGroup"}`) {
		t.Errorf("without readers, only the denials:\n%s", p)
	}
	p := GroupAccessPointPolicy(ap, []string{"arn:aws:iam::444455556666:role/r"}, []string{"111122223333/*", "_groups/team-a.json"}, []string{"111122223333/*"})
	for _, want := range []string{`"Resource":["` + ap + `/object/111122223333/*","` + ap + `/object/_groups/team-a.json"]`,
		`"Action":"s3:ListBucket","Condition":{"StringLike":{"s3:prefix":["111122223333/*"]}}`, `"AWS":["arn:aws:iam::444455556666:role/r"]`,
		`"Effect":"Deny","NotResource":["` + ap + `/object/111122223333/*","` + ap + `/object/_groups/team-a.json"],"Principal":"*"`,
		`"Condition":{"StringNotLike":{"s3:prefix":["111122223333/*"]}},"Effect":"Deny"`} {
		if !strings.Contains(p, want) {
			t.Errorf("policy lacks %s:\n%s", want, p)
		}
	}
}

func TestPartnerModels(t *testing.T) {
	want := []string{"us.amazon.ergo-1.0", "us.moonshotai.kimi-k3.1", "us.xai.grok-4.7", "us.zai.glm-5.3", "us.zai.glm-5.4"}
	if got := PartnerModels(); !slices.Equal(got, want) {
		t.Fatalf("PartnerModels from models.toml = %v", got)
	}
	text := AllowedModelsText()
	for _, sub := range []string{"OpenAI models", "xai.grok-4.7", "zai.glm-5.4"} {
		if !strings.Contains(text, sub) {
			t.Fatalf("AllowedModelsText() lacks %q: %s", sub, text)
		}
	}
	if strings.Contains(text, "openai.gpt-") {
		t.Fatalf("AllowedModelsText() should not list individual OpenAI models: %s", text)
	}
}

func TestTestCallTokens(t *testing.T) {
	for m, want := range map[string]int32{
		"us.anthropic.claude-haiku-5-5": 1, "anthropic.claude-opus-5-5": 1,
		"us.openai.gpt-6.3-astra": 16, "openai.gpt-oss-120b-1:0": 16,
		"us.xai.grok-4.7": 16, "us.moonshotai.kimi-k3.1": 16, "us.amazon.ergo-1.0": 16,
		"us.zai.glm-5.3": 16, "us.zai.glm-5.4": 16,
	} {
		if got := TestCallTokens(m); got != want {
			t.Errorf("TestCallTokens(%s) = %d, want %d", m, got, want)
		}
	}
}
