// Package policy holds every IAM and S3 policy document the tool creates, and a way to compare
// them with what AWS returns.
package policy

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	bedrocktoolkit "github.com/SUSE/bedrock-toolkit"
)

// Paths and fixed names. Every account resource name ends in the setup's id (see Names below), so
// several setups can share an account.
const (
	Path                = "/bedrock/"
	UsersPath           = "/bedrock-users/"
	BudgetActionsPolicy = "attach-bedrock-deny"
	LambdaPolicy        = "monthly-unpause"
	SchedulerPolicy     = "invoke-unpause-lambda"
	ScheduleExpression  = "cron(0 6 1 * ? *)"
	// DailyScheduleExpression runs the Lambda daily; DailyInput tells it to write the usage files and,
	// with central reporting on, the report.
	DailyScheduleExpression = "cron(0 7 * * ? *)"
	DailyInput              = `{"action":"daily"}`
	// UsageFilesPrefix is where the Lambda writes each user's daily usage in the cost export bucket.
	UsageFilesPrefix = "bedrock-admin/usage/"
	// ReaderMarkersPrefix is where sharing setups write a small marker object (one per reader id)
	// in the shared cost export bucket on apply and remove it on uninstall.
	ReaderMarkersPrefix = "bedrock-admin/readers/"
	InvokePolicyName    = "bedrock-invoke"
	BlockPolicyName     = "bedrock-personal-role-only"
	BlockSid            = "BedrockOnlyViaPersonalRole"
	SSOInlinePolicyName = "AwsSSOInlinePolicy"
	SSORolePathPrefix   = "/aws-reserved/sso.amazonaws.com/"
	OwnerTag            = "owner"
	ProductTag          = "product"
	IDTag               = "bedrock-admin:id"
	// ReportBucketTag marks the central report bucket made by fleet init, so fleet finds it.
	ReportBucketTag = "bedrock-admin:report-bucket"
	// ReportEventsTag marks the SQS queue fleet init --events made for a report bucket; its value is
	// the bucket's name, so the fleet web app finds the queue.
	ReportEventsTag = "bedrock-admin:report-events"
	// UsageTag on a personal role is s3://<bucket>/<prefix>/, where the user's daily usage files are.
	UsageTag               = "bedrock-admin:usage"
	CostAllocationOwnerTag = "iamPrincipal/owner"
	WebSearchPolicy        = "web-search"
	WebSearchTarget        = "web-search"
	WebSearchConnector     = "web-search"
	// WebSearchConnectorVersion is the tested AgentCore Web Search connector version.
	WebSearchConnectorVersion = "1.2.0"
)

// Names of an id's account resources. An id is 1-20 lowercase letters and digits, so every name
// fits AWS limits (IAM role names: 64) and a name maps back to exactly one id.
func UserPath(id string) string          { return UsersPath + id + "/" }
func DenyPolicyName(id string) string    { return "bedrock-deny-" + id }
func BudgetActionsRole(id string) string { return "bedrock-budget-actions-" + id }
func PauseTopicName(id string) string    { return "bedrock-pause-" + id }
func PauseTopicArn(region, account, id string) string {
	return fmt.Sprintf("arn:aws:sns:%s:%s:%s", region, account, PauseTopicName(id))
}
func PauseLambdaPermissionID(id string) string { return "sns-pause-" + id }
func LambdaName(id string) string              { return "bedrock-monthly-unpause-" + id }
func LambdaRole(id string) string              { return "bedrock-monthly-unpause-" + id }
func SchedulerRole(id string) string           { return "bedrock-monthly-unpause-scheduler-" + id }
func ScheduleName(id string) string            { return "bedrock-monthly-unpause-" + id }
func DailyScheduleName(id string) string       { return "bedrock-daily-" + id }

// ReportScheduleName is the daily report schedule of bedrock-admin 1.1, replaced by DailyScheduleName;
// apply removes it.
func ReportScheduleName(id string) string { return "bedrock-daily-report-" + id }
func WebSearchRole(id string) string      { return "bedrock-web-search-gateway-" + id }
func WebSearchGateway(id string) string   { return "bedrock-web-search-" + id }
func ExportName(id string) string         { return "bedrock-cur-" + id }
func IAMUsersPolicyName(id string) string { return "bedrock-iam-users-" + id }
func BucketName(account, id string) string {
	return "bedrock-cur-" + account + "-" + id
}

// UserRoleName and BudgetName are a user's personal role and budget: bedrock-user-<id>-<name> and
// bedrock-<id>-<name>.
func UserRoleName(id, name string) string { return "bedrock-user-" + id + "-" + name }
func BudgetName(id, name string) string   { return "bedrock-" + id + "-" + name }

// RoleForBudget maps a budget name to its personal role: bedrock-X ↔ bedrock-user-X.
func RoleForBudget(budget string) string {
	return "bedrock-user-" + strings.TrimPrefix(budget, "bedrock-")
}

// BudgetForRole maps a personal role name to its budget: bedrock-user-X ↔ bedrock-X.
func BudgetForRole(role string) string {
	return "bedrock-" + strings.TrimPrefix(role, "bedrock-user-")
}

// SplitUserRole returns the id and user name of a personal role name, ok false for other names.
func SplitUserRole(role string) (id, name string, ok bool) {
	rest, found := strings.CutPrefix(role, "bedrock-user-")
	if !found {
		return "", "", false
	}
	id, name, ok = strings.Cut(rest, "-")
	if !ok || id == "" || name == "" {
		return "", "", false
	}
	return id, name, true
}

// GatewaysArn matches the id's AgentCore gateway in region: AgentCore makes a gateway's ID from its
// name, a '-' and a random suffix.
func GatewaysArn(region, account, id string) string {
	return fmt.Sprintf("arn:aws:bedrock-agentcore:%s:%s:gateway/%s-*", region, account, WebSearchGateway(id))
}

// WebSearchToolArn is the AWS-owned Web Search tool.
func WebSearchToolArn(region string) string {
	return fmt.Sprintf("arn:aws:bedrock-agentcore:%s:aws:tool/web-search.v1", region)
}

func DenyPolicyArn(account, id string) string {
	return fmt.Sprintf("arn:aws:iam::%s:policy/bedrock/%s", account, DenyPolicyName(id))
}
func IAMUsersPolicyArn(account, id string) string {
	return fmt.Sprintf("arn:aws:iam::%s:policy/bedrock/%s", account, IAMUsersPolicyName(id))
}
func BudgetActionsRoleArn(account, id string) string {
	return fmt.Sprintf("arn:aws:iam::%s:role/bedrock/%s", account, BudgetActionsRole(id))
}

// UserRoleArn is the ARN of a personal role, under /bedrock-users/<id>/.
func UserRoleArn(account, id, role string) string {
	return fmt.Sprintf("arn:aws:iam::%s:role%s%s", account, UserPath(id), role)
}

// UserRolesArn matches every personal role of an id.
func UserRolesArn(account, id string) string { return UserRoleArn(account, id, "*") }
func LambdaArn(region, account, id string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s", region, account, LambdaName(id))
}

// DenyActions are the model-call actions blocked by a pause.
var DenyActions = []string{"bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream",
	"bedrock:CreateModelInvocationJob", "bedrock:CallWithBearerToken", "bedrock-agentcore:InvokeGateway"}

// BlockActions are the actions bedrock-admin block denies outside personal roles.
var BlockActions = []string{"bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream",
	"bedrock:CreateModelInvocationJob", "bedrock:CallWithBearerToken",
	"bedrock:InvokeAgent", "bedrock:InvokeFlow", "bedrock:RetrieveAndGenerate"}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type doc = map[string]any
type stmt = map[string]any

func document(s ...stmt) string {
	list := make([]any, len(s))
	for i := range s {
		list[i] = s[i]
	}
	return mustJSON(doc{"Version": "2012-10-17", "Statement": list})
}

// Deny is the pause policy AWS Budgets (or pause) attaches to a personal role and its IAM user.
func Deny() string {
	return document(stmt{"Sid": "PauseBedrockModelUsage", "Effect": "Deny", "Action": DenyActions, "Resource": "*"})
}

func BudgetActionsTrust(account string) string {
	return document(stmt{"Effect": "Allow", "Principal": doc{"Service": "budgets.amazonaws.com"},
		"Action": "sts:AssumeRole", "Condition": doc{
			"StringEquals": doc{"aws:SourceAccount": account},
			"ArnLike":      doc{"aws:SourceArn": fmt.Sprintf("arn:aws:budgets::%s:budget/*", account)}}})
}

// BudgetActionsPermissions lets AWS Budgets attach and detach the id's deny policy, on the id's
// personal roles and the IAM users tagged with the id only.
func BudgetActionsPermissions(account, id string) string {
	return document(
		stmt{"Sid": "PauseRoles", "Effect": "Allow", "Action": []string{"iam:AttachRolePolicy", "iam:DetachRolePolicy"},
			"Resource":  UserRolesArn(account, id),
			"Condition": doc{"ArnEquals": doc{"iam:PolicyARN": DenyPolicyArn(account, id)}}},
		stmt{"Sid": "PauseIAMUsers", "Effect": "Allow", "Action": []string{"iam:AttachUserPolicy", "iam:DetachUserPolicy"},
			"Resource": IAMUsersArn(account), "Condition": idUserCondition(account, id)},
	)
}

// IAMUsersArn matches every IAM user of the account.
func IAMUsersArn(account string) string { return fmt.Sprintf("arn:aws:iam::%s:user/*", account) }

func idUserCondition(account, id string) doc {
	return doc{"ArnEquals": doc{"iam:PolicyARN": DenyPolicyArn(account, id)},
		"StringEquals": doc{"aws:ResourceTag/" + IDTag: id}}
}

func ServiceTrust(service, account string) string {
	return document(stmt{"Effect": "Allow", "Principal": doc{"Service": service}, "Action": "sts:AssumeRole",
		"Condition": doc{"StringEquals": doc{"aws:SourceAccount": account}}})
}

// WebSearchGatewayTrust lets only the id's AgentCore gateway assume the gateway role.
func WebSearchGatewayTrust(region, account, id string) string {
	return document(stmt{"Effect": "Allow", "Principal": doc{"Service": "bedrock-agentcore.amazonaws.com"},
		"Action": "sts:AssumeRole", "Condition": doc{
			"StringEquals": doc{"aws:SourceAccount": account},
			"ArnLike":      doc{"aws:SourceArn": GatewaysArn(region, account, id)}}})
}

// WebSearchGatewayPermissions lets the gateway call Web Search, and nothing else.
func WebSearchGatewayPermissions(region, account, id string) string {
	return document(
		stmt{"Sid": "InvokeGateway", "Effect": "Allow", "Action": "bedrock-agentcore:InvokeGateway",
			"Resource": GatewaysArn(region, account, id)},
		stmt{"Sid": "WebSearch", "Effect": "Allow", "Action": "bedrock-agentcore:InvokeWebSearch",
			"Resource": WebSearchToolArn(region)},
	)
}

// PauseTopicPolicy lets only this account's AWS Budgets for this setup's budgets publish to the
// pause SNS topic.
func PauseTopicPolicy(topicArn, account, id string) string {
	return document(stmt{
		"Sid":       "BudgetsPublishPauseEvents",
		"Effect":    "Allow",
		"Principal": doc{"Service": "budgets.amazonaws.com"},
		"Action":    "sns:Publish",
		"Resource":  topicArn,
		"Condition": doc{
			"StringEquals": doc{"aws:SourceAccount": account},
			"ArnLike":      doc{"aws:SourceArn": fmt.Sprintf("arn:aws:budgets::%s:budget/%s*", account, BudgetName(id, ""))},
		},
	})
}

// LambdaPermissions lets the Lambda pause users on SNS budget notifications, enforce limits in the
// daily safety net, unpause/re-arm on the 1st while keeping manual pauses in place, and write
// snapshots and usage files, for the id's users only; with reportBucket, also write this account's
// central report.
func LambdaPermissions(region, account, id, bucket, snapshotPrefix, exportPrefix, reportBucket string) string {
	s := []stmt{
		{"Sid": "Budgets", "Effect": "Allow", "Action": []string{
			"budgets:ViewBudget",
			"budgets:DescribeBudget",
			"budgets:DescribeBudgets",
			"budgets:DescribeNotificationsForBudget",
			"budgets:DescribeSubscribersForNotification",
			// Legacy Budget Actions permissions kept for migrating unmigrated users cleanly.
			"budgets:DescribeBudgetActionsForAccount",
			"budgets:DescribeBudgetActionsForBudget",
			"budgets:DescribeBudgetAction",
			"budgets:ExecuteBudgetAction",
			"budgets:DescribeBudgetActionHistories",
		}, "Resource": "*"},
		{"Sid": "ListUserRoles", "Effect": "Allow", "Action": "iam:ListRoles", "Resource": "*"},
		{"Sid": "ReadUserRoles", "Effect": "Allow", "Action": []string{"iam:ListRoleTags", "iam:ListAttachedRolePolicies", "iam:GetRole"},
			"Resource": UserRolesArn(account, id)},
		{"Sid": "TagUserRoles", "Effect": "Allow", "Action": []string{"iam:TagRole", "iam:UntagRole"},
			"Resource": UserRolesArn(account, id)},
		{"Sid": "PauseUserRoles", "Effect": "Allow", "Action": []string{"iam:AttachRolePolicy", "iam:DetachRolePolicy"},
			"Resource":  UserRolesArn(account, id),
			"Condition": doc{"ArnEquals": doc{"iam:PolicyARN": DenyPolicyArn(account, id)}}},
		{"Sid": "PauseIAMUsers", "Effect": "Allow", "Action": []string{"iam:AttachUserPolicy", "iam:DetachUserPolicy"},
			"Resource": IAMUsersArn(account), "Condition": idUserCondition(account, id)},
		{"Sid": "Snapshots", "Effect": "Allow", "Action": "s3:PutObject",
			"Resource": fmt.Sprintf("arn:aws:s3:::%s/%s/*", bucket, snapshotPrefix)},
		{"Sid": "ReadCostExport", "Effect": "Allow", "Action": "s3:GetObject",
			"Resource": fmt.Sprintf("arn:aws:s3:::%s/%s/*", bucket, exportPrefix)},
		{"Sid": "ListCostExport", "Effect": "Allow", "Action": "s3:ListBucket", "Resource": "arn:aws:s3:::" + bucket,
			"Condition": doc{"StringLike": doc{"s3:prefix": exportPrefix + "/*"}}},
		{"Sid": "UsageFiles", "Effect": "Allow", "Action": "s3:PutObject",
			"Resource": fmt.Sprintf("arn:aws:s3:::%s/%s%s/*", bucket, UsageFilesPrefix, id)},
		{"Sid": "Logs", "Effect": "Allow", "Action": []string{"logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"},
			"Resource": fmt.Sprintf("arn:aws:logs:%s:%s:log-group:/aws/lambda/%s:*", region, account, LambdaName(id))},
	}
	if reportBucket != "" {
		s = append(s,
			stmt{"Sid": "CentralReport", "Effect": "Allow", "Action": "s3:PutObject",
				"Resource": fmt.Sprintf("arn:aws:s3:::%s/%s/*", reportBucket, account)},
			stmt{"Sid": "ReadConfigSnapshot", "Effect": "Allow", "Action": "s3:GetObject",
				"Resource": fmt.Sprintf("arn:aws:s3:::%s/%s/config.json", bucket, snapshotPrefix)})
	}
	return document(s...)
}

func SchedulerPermissions(region, account, id string) string {
	return document(stmt{"Effect": "Allow", "Action": "lambda:InvokeFunction", "Resource": LambdaArn(region, account, id)})
}

// CurBucket lets only AWS Data Exports write to the cost export bucket.
func CurBucket(bucket, account string) string {
	return document(stmt{"Sid": "AllowDataExportsToWrite", "Effect": "Allow",
		"Principal": doc{"Service": []string{"bcm-data-exports.amazonaws.com", "billingreports.amazonaws.com"}},
		"Action":    []string{"s3:PutObject", "s3:GetBucketPolicy"},
		"Resource":  []string{"arn:aws:s3:::" + bucket, "arn:aws:s3:::" + bucket + "/*"},
		"Condition": doc{"StringLike": doc{"aws:SourceAccount": account,
			"aws:SourceArn": []string{fmt.Sprintf("arn:aws:cur:us-east-1:%s:definition/*", account),
				fmt.Sprintf("arn:aws:bcm-data-exports:us-east-1:%s:export/*", account)}}}})
}

// UserTrust lets only the matching SSO identity assume a personal role, with its email as the
// session name, and, when iamUser is set, that IAM user of the account, with the same session name.
func UserTrust(account, email, iamUser string) string {
	root := doc{"AWS": fmt.Sprintf("arn:aws:iam::%s:root", account)}
	s := []stmt{{"Effect": "Allow", "Principal": root,
		"Action": "sts:AssumeRole", "Condition": doc{
			"ArnLike":      doc{"aws:PrincipalArn": fmt.Sprintf("arn:aws:iam::%s:role/aws-reserved/sso.amazonaws.com/*/AWSReservedSSO_*", account)},
			"StringLike":   doc{"aws:userid": "*:" + email},
			"StringEquals": doc{"sts:RoleSessionName": email}}}}
	if iamUser != "" {
		s = append(s, stmt{"Sid": "IAMUser", "Effect": "Allow", "Principal": root, "Action": "sts:AssumeRole",
			"Condition": doc{"StringEquals": doc{"aws:PrincipalType": "User", "aws:username": iamUser,
				"sts:RoleSessionName": email}}})
	}
	return document(s...)
}

// UserTrustIAMUser returns the IAM user name allowed by a personal role's trust policy (its
// IAMUser statement's aws:username condition), or "" when the role doesn't allow an IAM user.
func UserTrustIAMUser(policyDoc string) string {
	var d struct {
		Statement []struct {
			Sid       string
			Condition map[string]map[string]any
		}
	}
	if json.Unmarshal([]byte(policyDoc), &d) != nil {
		return ""
	}
	for _, st := range d.Statement {
		if st.Sid != "IAMUser" {
			continue
		}
		if eq := st.Condition["StringEquals"]; eq != nil {
			if u, ok := eq["aws:username"].(string); ok {
				return u
			}
		}
	}
	return ""
}

// IAMUsers is the managed policy attached to the IAM users that may use personal roles: assume a
// personal role (each role's trust admits only its own IAM user), read their own tags (bedrock
// setup reads the email from them) and the bedrock-admin block deny, so their access keys can't
// call models directly.
func IAMUsers(account, id string) string {
	s := []stmt{
		{"Sid": "AssumeBedrockPersonalRole", "Effect": "Allow", "Action": "sts:AssumeRole", "Resource": UserRolesArn(account, id)},
		{"Sid": "ReadOwnTags", "Effect": "Allow", "Action": "iam:ListUserTags", "Resource": []string{
			fmt.Sprintf("arn:aws:iam::%s:user/${aws:username}", account),
			fmt.Sprintf("arn:aws:iam::%s:user/*/${aws:username}", account)}},
	}
	s = append(s, stmt{"Sid": BlockSid, "Effect": "Deny", "Action": BlockActions, "Resource": "*"})
	return document(s...)
}

// PartnerModels are the models from providers other than Anthropic and OpenAI in the built-in
// models.toml, with the prefix listed there. Personal roles may call these model versions like
// Claude and OpenAI models: through any inference profile or their foundation model, in any region.
var PartnerModels = sync.OnceValue(func() []string {
	var f struct {
		Models []string `toml:"models"`
	}
	if _, err := toml.Decode(string(bedrocktoolkit.ModelsTOML), &f); err != nil {
		panic("built-in models.toml: " + err.Error()) // TestPartnerModels guards it
	}
	var out []string
	for _, m := range f.Models {
		if m = strings.TrimSpace(m); m != "" && !strings.Contains(m, "anthropic.") && !IsOpenAI(m) && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
})

// partnerFoundationModels are PartnerModels' foundation model IDs.
var partnerFoundationModels = sync.OnceValue(func() []string {
	var out []string
	for _, m := range PartnerModels() {
		if fm := FoundationModelID(m); !slices.Contains(out, fm) {
			out = append(out, fm)
		}
	}
	return out
})

// IsClaude reports whether a model ID or inference profile ID is an Anthropic Claude model.
func IsClaude(model string) bool { return strings.Contains(model, "anthropic.claude-") }

// IsOpenAI reports whether a model ID or inference profile ID is an OpenAI model.
func IsOpenAI(model string) bool { return strings.HasPrefix(FoundationModelID(model), "openai.") }

// TestCallTokens is the most output tokens a test call asks for: 1 for Claude, to cost the least;
// 16 for other providers, as some (Kimi, Grok, Ergo) reject fewer.
func TestCallTokens(model string) int32 {
	if IsClaude(model) {
		return 1
	}
	return 16
}

// AllowedModelsText describes the models AllowedModel accepts, for messages.
func AllowedModelsText() string {
	s := "Anthropic Claude models except Fable, OpenAI models"
	if fms := partnerFoundationModels(); len(fms) > 0 {
		s += ", and " + strings.Join(fms, ", ") + " (with any inference profile prefix)"
	}
	return s
}

// AllowedModel reports whether UserInvoke can let personal roles call a model ID or inference profile
// ID. It is the only rule on which models models: and models.toml may list: Claude models except
// Fable, OpenAI models, and the PartnerModels versions with any prefix or none.
func AllowedModel(model string) bool {
	return (IsClaude(model) && !strings.Contains(model, "anthropic.claude-fable")) ||
		IsOpenAI(model) ||
		slices.Contains(partnerFoundationModels(), FoundationModelID(model))
}

var geoPrefixes = []string{"us.", "eu.", "apac.", "global.", "jp.", "au.", "ca.", "us-gov."}

// FoundationModelID strips the cross-region inference profile prefix (us., eu., ...).
func FoundationModelID(model string) string {
	for _, p := range geoPrefixes {
		if m, ok := strings.CutPrefix(model, p); ok {
			return m
		}
	}
	return model
}

// ListedModelsSid is the statement that allows only the models listed in the config.
const ListedModelsSid = "InvokeListedModelsOnly"

// OpenAIModelsSid is the statement that allows OpenAI models when no models are listed.
const OpenAIModelsSid = "InvokeOpenAIModels"

// PartnerModelsSid is the statement that allows PartnerModels when no models are listed.
const PartnerModelsSid = "InvokePartnerModels"

// DefaultProjectSid is the statement that allows the account's default Bedrock project, which the
// Responses API (used by Codex) authorizes in addition to the model.
const DefaultProjectSid = "InvokeDefaultProject"

// invokeStmts allow calling the listed models, through their inference profiles and the foundation
// models those route to in any region, or any Claude model, any OpenAI model and every
// PartnerModels version when none are listed, all in the default project of any region.
func invokeStmts(account string, models []string) []stmt {
	actions := []string{"bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream"}
	project := stmt{"Sid": DefaultProjectSid, "Effect": "Allow", "Action": actions,
		"Resource": fmt.Sprintf("arn:aws:bedrock:*:%s:project/default", account)}
	if len(models) == 0 {
		out := []stmt{
			{"Sid": "InvokeClaudeModelsOnly", "Effect": "Allow", "Action": actions,
				"Resource": []string{"arn:aws:bedrock:*::foundation-model/anthropic.claude-*",
					fmt.Sprintf("arn:aws:bedrock:*:%s:inference-profile/*anthropic.claude-*", account)}},
			{"Sid": OpenAIModelsSid, "Effect": "Allow", "Action": actions,
				"Resource": []string{"arn:aws:bedrock:*::foundation-model/openai.*",
					fmt.Sprintf("arn:aws:bedrock:*:%s:inference-profile/*openai.*", account)}},
		}
		var res []string
		for _, fm := range partnerFoundationModels() {
			res = append(res, "arn:aws:bedrock:*::foundation-model/"+fm,
				fmt.Sprintf("arn:aws:bedrock:*:%s:inference-profile/*%s", account, fm))
		}
		if len(res) > 0 {
			out = append(out, stmt{"Sid": PartnerModelsSid, "Effect": "Allow", "Action": actions, "Resource": res})
		}
		return append(out, project)
	}
	var res []string
	seen := map[string]bool{}
	add := func(r string) {
		if !seen[r] {
			seen[r] = true
			res = append(res, r)
		}
	}
	for _, m := range models {
		if fm := FoundationModelID(m); fm != m {
			add(fmt.Sprintf("arn:aws:bedrock:*:%s:inference-profile/%s", account, m))
		}
		add("arn:aws:bedrock:*::foundation-model/" + FoundationModelID(m))
	}
	return []stmt{{"Sid": ListedModelsSid, "Effect": "Allow", "Action": actions, "Resource": res}, project}
}

// ListedModels returns the models a UserInvoke document allows, or nil when it allows any Claude model,
// any OpenAI model and PartnerModels.
func ListedModels(policyDoc string) ([]string, error) {
	var d struct {
		Statement []struct {
			Sid      string
			Resource any
		}
	}
	if err := json.Unmarshal([]byte(policyDoc), &d); err != nil {
		return nil, err
	}
	for _, st := range d.Statement {
		if st.Sid != ListedModelsSid {
			continue
		}
		var res []string
		switch r := st.Resource.(type) {
		case string:
			res = []string{r}
		case []any:
			for _, v := range r {
				if s, ok := v.(string); ok {
					res = append(res, s)
				}
			}
		}
		var out []string
		profiles := map[string]bool{}
		for _, r := range res {
			if _, id, ok := strings.Cut(r, ":inference-profile/"); ok {
				out = append(out, id)
				profiles[FoundationModelID(id)] = true
			}
		}
		for _, r := range res {
			if _, id, ok := strings.Cut(r, "::foundation-model/"); ok && !profiles[id] {
				out = append(out, id)
			}
		}
		return out, nil
	}
	return nil, nil
}

// UserInvoke allows the listed models, or any Claude model, any OpenAI model and PartnerModels when
// none are listed, and always denies the Claude Fable family. It lets the user read their own budget
// and their own role's tags, for bedrock usage. With a usageBucket, it lets the user read their own
// daily usage files there. With a webSearchRegion, it also allows calling the id's AgentCore gateway
// there.
func UserInvoke(account, id, role, budget, usageBucket, webSearchRegion string, models []string) string {
	budgetArn := fmt.Sprintf("arn:aws:budgets::%s:budget/%s", account, budget)
	s := append(invokeStmts(account, models), []stmt{
		{"Sid": "DiscoverModels", "Effect": "Allow", "Action": []string{"bedrock:ListFoundationModels",
			"bedrock:GetFoundationModel", "bedrock:ListInferenceProfiles", "bedrock:GetInferenceProfile"}, "Resource": "*"},
		{"Sid": "DenyUnapprovedFableModels", "Effect": "Deny",
			"Action": []string{"bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream", "bedrock:CreateModelInvocationJob"},
			"Resource": []string{"arn:aws:bedrock:*::foundation-model/anthropic.claude-fable*",
				fmt.Sprintf("arn:aws:bedrock:*:%s:inference-profile/*anthropic.claude-fable*", account)}},
		{"Sid": "ReadOwnBudget", "Effect": "Allow", "Action": []string{"budgets:ViewBudget",
			"budgets:DescribeNotificationsForBudget", "budgets:DescribeSubscribersForNotification",
			"budgets:DescribeBudgetActionsForBudget", "budgets:DescribeBudgetActionHistories"},
			"Resource": []string{budgetArn, budgetArn + "/action/*"}},
		{"Sid": "ReadOwnRole", "Effect": "Allow", "Action": []string{"iam:GetRole", "iam:ListRoleTags", "iam:GetRolePolicy"},
			"Resource": UserRoleArn(account, id, role)},
	}...)
	if usageBucket != "" {
		s = append(s,
			stmt{"Sid": "ReadOwnUsage", "Effect": "Allow", "Action": "s3:GetObject",
				"Resource": "arn:aws:s3:::" + usageBucket + "/" + UserUsagePrefix(id, role) + "*"},
			stmt{"Sid": "FindUsageBucket", "Effect": "Allow", "Action": "s3:GetBucketLocation",
				"Resource": "arn:aws:s3:::" + usageBucket},
			// Lets S3 answer NoSuchKey rather than AccessDenied for a file not written yet.
			stmt{"Sid": "ListOwnUsage", "Effect": "Allow", "Action": "s3:ListBucket",
				"Resource":  "arn:aws:s3:::" + usageBucket,
				"Condition": map[string]any{"StringLike": map[string]any{"s3:prefix": UserUsagePrefix(id, role) + "*"}}})
	}
	if webSearchRegion != "" {
		s = append(s,
			stmt{"Sid": "WebSearch", "Effect": "Allow", "Action": "bedrock-agentcore:InvokeGateway",
				"Resource": GatewaysArn(webSearchRegion, account, id)},
			stmt{"Sid": "FindWebSearchGateway", "Effect": "Allow", "Action": "bedrock-agentcore:ListGateways", "Resource": "*"},
			stmt{"Sid": "ReadWebSearchGateway", "Effect": "Allow", "Action": "bedrock-agentcore:GetGateway",
				"Resource": GatewaysArn(webSearchRegion, account, id)})
	}
	return document(s...)
}

// BlockStatement is the deny of bedrock-admin block, as one statement (for an SCP or a permission set).
func BlockStatement(adminPermissionSets []string) map[string]any {
	cond := doc{"ArnLike": doc{"aws:PrincipalArn": ssoRoleArn}}
	if sets := cleanPermissionSets(adminPermissionSets); len(sets) > 0 {
		arns := make([]string, 0, len(sets))
		for _, ps := range sets {
			arns = append(arns, ssoRoleArnPrefix+ps+"_*")
		}
		cond["ArnNotLike"] = doc{"aws:PrincipalArn": strAny(arns)}
	}
	return stmt{"Sid": BlockSid, "Effect": "Deny", "Action": BlockActions, "Resource": "*", "Condition": cond}
}

// Block is the full bedrock-admin block policy document, pretty-printed for the org admin.
func Block(adminPermissionSets []string) string {
	b, _ := json.MarshalIndent(doc{"Version": "2012-10-17", "Statement": []any{BlockStatement(adminPermissionSets)}}, "", "  ")
	return string(b) + "\n"
}

// AssumePersonalRoles is what users' permission sets need so they can assume their personal role.
func AssumePersonalRoles() string {
	b, _ := json.MarshalIndent(doc{"Version": "2012-10-17", "Statement": []any{AssumeStatement()}}, "", "  ")
	return string(b) + "\n"
}

// Decode turns a policy document as returned by IAM (URL-encoded) into plain JSON.
func Decode(s string) string {
	if strings.HasPrefix(s, "%7B") || strings.HasPrefix(s, "%7b") {
		if d, err := url.QueryUnescape(s); err == nil {
			return d
		}
	}
	return s
}

// Equal compares two policy documents, ignoring formatting, key order, the order of string lists,
// and whether a one-element list is written as a plain string.
func Equal(a, b string) bool {
	var x, y any
	if json.Unmarshal([]byte(Decode(a)), &x) != nil || json.Unmarshal([]byte(Decode(b)), &y) != nil {
		return false
	}
	return reflect.DeepEqual(normalize(x), normalize(y))
}

func normalize(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = normalize(e)
		}
		return out
	case []any:
		if len(t) == 1 {
			return normalize(t[0])
		}
		strs := make([]string, 0, len(t))
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				out := make([]any, len(t))
				for i := range t {
					out[i] = normalize(t[i])
				}
				return out
			}
			strs = append(strs, s)
		}
		sort.Strings(strs)
		out := make([]any, len(strs))
		for i, s := range strs {
			out[i] = s
		}
		return out
	}
	return v
}

// AllowsAssumePersonalRole reports whether a policy document allows sts:AssumeRole on personal roles.
func AllowsAssumePersonalRole(document string) bool {
	var d struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if json.Unmarshal([]byte(Decode(document)), &d) != nil {
		return false
	}
	var list []map[string]any
	if json.Unmarshal(d.Statement, &list) != nil {
		var one map[string]any
		if json.Unmarshal(d.Statement, &one) != nil {
			return false
		}
		list = []map[string]any{one}
	}
	for _, s := range list {
		if s["Effect"] != "Allow" || !covers(strList(s["Action"]), "sts:AssumeRole") {
			continue
		}
		for _, r := range strList(s["Resource"]) {
			if r == "*" || strings.Contains(r, ":role/bedrock-users/") || strings.HasSuffix(r, ":role/*") {
				return true
			}
		}
	}
	return false
}

func strList(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// AllowsCentralReportPut reports whether an IAM policy document allows s3:PutObject on
// arn:aws:s3:::<bucket>/<account>/* without an explicit Deny covering it.
func AllowsCentralReportPut(document, bucket, account string) bool {
	if bucket == "" || account == "" {
		return false
	}
	var d struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if json.Unmarshal([]byte(Decode(document)), &d) != nil {
		return false
	}
	var list []map[string]any
	if json.Unmarshal(d.Statement, &list) != nil {
		var one map[string]any
		if json.Unmarshal(d.Statement, &one) != nil {
			return false
		}
		list = []map[string]any{one}
	}
	wantPrefix := fmt.Sprintf("arn:aws:s3:::%s/%s/*", bucket, account)
	wantSample := fmt.Sprintf("arn:aws:s3:::%s/%s/report.json", bucket, account)
	allowed := false
	for _, s := range list {
		if !covers(strList(s["Action"]), "s3:PutObject") {
			continue
		}
		res := strList(s["Resource"])
		if !covers(res, wantPrefix) && !covers(res, wantSample) {
			continue
		}
		switch s["Effect"] {
		case "Deny":
			return false
		case "Allow":
			allowed = true
		}
	}
	return allowed
}

// covers reports whether a list of IAM action or resource patterns matches want.
func covers(patterns []string, want string) bool {
	for _, p := range patterns {
		if strings.EqualFold(p, want) || p == "*" {
			return true
		}
		if strings.HasSuffix(p, "*") && strings.HasPrefix(strings.ToLower(want), strings.ToLower(strings.TrimSuffix(p, "*"))) {
			return true
		}
	}
	return false
}

// DelegateToAccessPointsSid is the bucket policy statement that lets the bucket owner's access
// points (one per fleet group) decide who reads; fleet group add checks for it.
const DelegateToAccessPointsSid = "DelegateReadsToAccessPoints"

// ReportBucketPolicy lets the accounts of orgID, or the listed accounts, write their own reports
// (<bucket>/<their account>/...) to the central report bucket, and nothing else: they can't read
// it, not even their own reports (a setup's admin uses bedrock-admin usage). Reads through the access points of owner (the
// bucket's account, one per fleet group) are delegated to the access point policies. It also
// denies requests without TLS. Everything else stays with the bucket's own account.
func ReportBucketPolicy(bucket, owner, orgID string, accounts []string) string {
	own := fmt.Sprintf("arn:aws:s3:::%s/${aws:PrincipalAccount}/*", bucket)
	bucketARN := "arn:aws:s3:::" + bucket
	setups := func(s stmt, cond doc) stmt {
		if orgID != "" {
			s["Principal"] = "*"
			cond = mergeCond(cond, doc{"StringEquals": doc{"aws:PrincipalOrgID": orgID}})
		} else {
			arns := make([]string, len(accounts))
			for i, a := range accounts {
				arns[i] = "arn:aws:iam::" + a + ":root"
			}
			s["Principal"] = doc{"AWS": arns}
		}
		if len(cond) > 0 {
			s["Condition"] = cond
		}
		return s
	}
	return document(
		setups(stmt{"Sid": "SetupsWriteTheirOwnReport", "Effect": "Allow", "Action": "s3:PutObject", "Resource": own}, nil),
		stmt{"Sid": DelegateToAccessPointsSid, "Effect": "Allow", "Principal": "*",
			"Action":    []string{"s3:GetObject", "s3:ListBucket"},
			"Resource":  []string{bucketARN, bucketARN + "/*"},
			"Condition": doc{"StringEquals": doc{"s3:DataAccessPointAccount": owner}}},
		stmt{"Sid": "DenyInsecureTransport", "Effect": "Deny", "Principal": "*", "Action": "s3:*",
			"Resource":  []string{bucketARN, bucketARN + "/*"},
			"Condition": doc{"Bool": doc{"aws:SecureTransport": "false"}}})
}

// mergeCond merges condition blocks operator by operator.
func mergeCond(a, b doc) doc {
	out := doc{}
	for _, c := range []doc{a, b} {
		for op, kv := range c {
			m, _ := out[op].(doc)
			if m == nil {
				m = doc{}
			}
			for k, v := range kv.(doc) {
				m[k] = v
			}
			out[op] = m
		}
	}
	return out
}

// AccessPointARN is the ARN of an S3 access point.
func AccessPointARN(region, account, name string) string {
	return fmt.Sprintf("arn:aws:s3:%s:%s:accesspoint/%s", region, account, name)
}

// GroupAccessPointPolicy lets readers (IAM principal ARNs) read, through the access point apARN,
// the objects matching objects (key patterns) and list the keys matching listPrefixes (s3:prefix
// patterns). It denies everyone else's reads and lists through the access point, so a principal
// of the bucket's own account, whose IAM policy alone would do, can't read past the group either.
// It is empty when there is nothing to read.
func GroupAccessPointPolicy(apARN string, readers, objects, listPrefixes []string) string {
	if len(objects) == 0 {
		return ""
	}
	res := make([]string, len(objects))
	for i, o := range objects {
		res[i] = apARN + "/object/" + o
	}
	var stmts []stmt
	if len(readers) > 0 {
		stmts = append(stmts, stmt{"Sid": "GroupReadersReadMembers", "Effect": "Allow", "Principal": doc{"AWS": readers},
			"Action": "s3:GetObject", "Resource": res})
		if len(listPrefixes) > 0 {
			stmts = append(stmts, stmt{"Sid": "GroupReadersListMembers", "Effect": "Allow", "Principal": doc{"AWS": readers},
				"Action": "s3:ListBucket", "Resource": apARN,
				"Condition": doc{"StringLike": doc{"s3:prefix": listPrefixes}}})
		}
	}
	stmts = append(stmts, stmt{"Sid": "DenyReadsOutsideTheGroup", "Effect": "Deny", "Principal": "*",
		"Action": "s3:GetObject", "NotResource": res})
	list := stmt{"Sid": "DenyListsOutsideTheGroup", "Effect": "Deny", "Principal": "*", "Action": "s3:ListBucket", "Resource": apARN}
	if len(listPrefixes) > 0 {
		list["Condition"] = doc{"StringNotLike": doc{"s3:prefix": listPrefixes}}
	}
	return document(append(stmts, list)...)
}

// UserUsagePrefix is the key prefix of a user's daily usage files in the cost export bucket.
// ReaderMarkerKey is the object key a sharing setup writes in the shared cost export bucket.
func ReaderMarkerKey(id string) string { return ReaderMarkersPrefix + id }

func UserUsagePrefix(id, role string) string { return UsageFilesPrefix + id + "/" + role + "/" }

// ReportEventsQueuePolicy lets the report bucket, and only it, send its S3 events to the queue.
func ReportEventsQueuePolicy(queueARN, bucket, owner string) string {
	return document(
		stmt{"Sid": "ReportBucketSendsEvents", "Effect": "Allow", "Principal": doc{"Service": "s3.amazonaws.com"},
			"Action": "sqs:SendMessage", "Resource": queueARN,
			"Condition": doc{"ArnEquals": doc{"aws:SourceArn": "arn:aws:s3:::" + bucket},
				"StringEquals": doc{"aws:SourceAccount": owner}}},
		stmt{"Sid": "DenyInsecureTransport", "Effect": "Deny", "Principal": "*", "Action": "sqs:*", "Resource": queueARN,
			"Condition": doc{"Bool": doc{"aws:SecureTransport": "false"}}})
}
