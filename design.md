# Amazon Bedrock: design

How and why per-person Bedrock budgets work, for reviewers in IT, security and finance. To set it
up, see the [admin guide](admin-guide.md). Users follow the [user guide](user-guide.md).

## Contents

1. [Goals](#1-goals)
2. [Key concepts](#2-key-concepts)
3. [Desired state: `bedrock.yaml`](#3-desired-state-bedrockyaml)
4. [Account setup steps](#4-account-setup-steps)
5. [Personal roles](#5-personal-roles)
6. [Budgets and the pause](#6-budgets-and-the-pause)
7. [Pause states and limit changes](#7-pause-states-and-limit-changes)
8. [The monthly Lambda, snapshots and central reports](#8-the-monthly-lambda-snapshots-and-central-reports)
9. [Usage and untracked spend](#9-usage-and-untracked-spend)
10. [The `id`: several setups in one account](#10-the-id-several-setups-in-one-account)
11. [Security model](#11-security-model)
12. [Behavior and limits](#12-behavior-and-limits)
13. [Testing](#13-testing)
14. [Implementation and release](#14-implementation-and-release)
15. [Later and open items](#15-later-and-open-items)

## 1. Goals

- Each user has a monthly Bedrock budget. When they reach it, only they are paused.
- One command, `bedrock-admin apply`, sets up the whole account. It is safe to re-run.
- Users are managed by editing one file, reviewed in Git and applied by `apply`.
- One view of everyone's spend, this month or past months, including spend outside the budgets.
- Direct model calls outside personal roles can be blocked, not only reported.
- Configuration (who has access, limits) lives only in the file. Runtime actions (`pause`,
  `unpause`) stay commands, and re-applying the file never undoes them.
- Raising a paused user's limit in the file is enough to restore their access.
- Everything is headless: flags, `--json`, `--yes` and meaningful exit codes (0 ok, 1 error, 2 ran
  fine but found a problem).

There are three CLIs:

| CLI | For | Commands |
| --- | --- | --- |
| `bedrock-admin` | The account admin | `login`, `whoami`, `configure`, `doctor`, `models`, `plan`, `apply`, `export`, `uninstall`, `move`, `setups`, `users`, `pause`, `unpause`, `usage`, `block`, `web` |
| `bedrock-fleet` | The central admin, group readers | `init`, `report`, `show`, `group`, `account`, `web` |
| `bedrock` | Users | `configure`, `login`, `whoami`, `setup`, `doctor`, `claude`, `models`, `usage`, `web` |

## 2. Key concepts

### SSO users and IAM users

| | IAM Identity Center (SSO) | IAM user |
| --- | --- | --- |
| Credentials | Temporary only | Password or long-lived access keys |
| Lifecycle | Managed centrally from the identity provider; offboarding is automatic | Managed separately in each account |
| Caller ARN | `...:assumed-role/AWSReservedSSO_<Set>_<id>/achen@example.com` | `...:user/achen` |
| CLI sign-in | `bedrock login` (`bedrock-admin login` for admins) | Access key (no console access needed) |

SSO is the default. A user without SSO may sign in with an IAM user's access key instead (`iam_user:`
on their entry, see [IAM users](#iam-users)); they still go through their personal role, with the
same budget and pause.

### Why SSO alone is not enough for per-person budgets

- Everyone assigned a permission set shares one IAM role in the account.
- The person's email appears only as the session name, at the end of the caller ARN.
- The session name is enough for reports: the cost export's `line_item_iam_principal` column has
  it.
- It is not enough for AWS Budgets, which filters on tags, not on parts of an ARN.
- A budget pause on the shared role would pause everyone who uses it.

So each person gets their own IAM role, with their own tags.

### Resource tags and IAM principal tags

| | Resource tag | IAM principal tag |
| --- | --- | --- |
| Answers | What was used? | Who used it? |
| Set on | The resource (EC2, S3, inference profile) | The IAM role or user making the call |
| Services | Most AWS services | Amazon Bedrock only |
| Can be activated | After a tagged resource has cost | After the tagged principal has made at least one Bedrock call, then up to 24 hours |
| CUR 2.0 key | `resourceTags/...` | `iamPrincipal/...` |

The same key, for example `owner`, can exist as both types. They are separate cost allocation tags
and must be activated separately. The budgets use the IAM principal tag `iamPrincipal/owner`.
Reference: [Using IAM principal for cost allocation](https://docs.aws.amazon.com/awsaccountbilling/latest/aboutv2/iam-principal-cost-allocation.html).

### How Claude models are billed

Claude models are billed through AWS Marketplace, one product per model, for example
`Claude Sonnet 4.5 (Amazon Bedrock Edition)`. A budget or report filtered on the service "Amazon
Bedrock" misses most model spend. The budgets filter on the owner tag instead, which covers
Marketplace charges too.

### Design decisions

| Decision | Chosen | Rejected and why |
| --- | --- | --- |
| Identity | SSO | IAM users: long-lived keys, separate lifecycle, not covered by SSO offboarding |
| Per-person cost attribution | IAM principal tag on a personal role | Application inference profiles per user: one per user per model, too many. SSO session tags: need IT changes, and billing support is unconfirmed. |
| Per-person enforcement | Budget threshold SNS notifications trigger the setup's Lambda to attach a shared deny policy to the personal role | A deny on the shared SSO role: pauses everyone, or needs one conditional policy per user, and Identity Center may overwrite it |
| Model access | Anthropic Claude models and OpenAI models, or only those in `models:`, plus the built-in baseline models (which include OpenAI and five partner model versions from other providers); the Claude Fable family is always denied (not approved) | All models: less predictable spend, and most use is Claude/OpenAI. Per-model budgets: Budgets can't pause per model. |
| Getting into the personal role | SSO (or an IAM user's access key), then `sts:AssumeRole` (role chaining) | IAM account access manager: no chaining, but IT must enable it in the management account. See [Later](#15-later-and-open-items). |
| Configuration | A desired-state file and `plan`/`apply` | Copy-paste commands and per-user scripts: easy to drift, no review |
| Reading spend | The cost export's Parquet files, read directly | Cost Explorer: can't group by caller. A query engine (DuckDB): an extra install for four columns. |

## 3. Desired state: `bedrock.yaml`

One file describes the account and its users. It has no secrets, only names, so it can live in
Git. `bedrock-admin plan` compares it with the account, and `bedrock-admin apply` makes the account
match.

```yaml
id: acmeprod                    # names and tags what apply creates; default bedrock
account: "111122223333"
region: us-west-2
profile: bedrock-admin          # AWS profile
product: genai-tools            # product tag on every personal role; a user's product: overrides it

models:                         # optional: the only models users may call, with the baseline; checked by apply and doctor
  - us.anthropic.claude-opus-5-5
  - us.anthropic.claude-sonnet-5-5
  - us.anthropic.claude-haiku-5-5

defaults:
  limit_usd: 50
  pause_at_percent: 100         # pause when actual spend reaches this % of the limit
  alert_at_percent: [80]        # email alerts on actual spend; [] for none
  notify: owner                 # the user's email, or a fixed address
  additional_notify_emails: [finops@example.com] # optional, added to every budget

cost_export:                    # optional; the default bucket is bedrock-cur-<account>-<id>
  bucket: bedrock-cur-111122223333-acmeprod
  tags: {}                      # optional: extra tags on the bucket, the Lambda and its roles, e.g. one an org cleanup job requires

sso:                            # optional: users' SSO sign-in, added to the setup commands
  start_url: https://example.awsapps.com/start
  region: us-east-1
  role: Developer               # optional: the users' permission set

web_search:                     # optional: Step 1.8
  enabled: false                # true needs region us-east-1, eu-west-1 or ap-northeast-1
  exclude_domains: [example.com]

data_retention:                 # optional: Step 1.5; unset is none in every enabled region
  regions: [us-east-1, us-west-2] # optional: only these
  # mode: unmanaged             # not recommended: leave every region alone (plan and doctor warn)

report:                         # optional: central reporting, see section 8
  bucket: bedrock-reports-999999999999
  region: us-east-1             # the bucket's region
  # include_emails: false       # opt out: counts only (default: each user's email)

users:
  - email: achen@example.com
  - email: bkim@example.com
    limit_usd: 100
    pause_at_percent: 110
    additional_notify_emails: [research-lead@example.com] # adds to the defaults
    product: research             # this user's role gets another product tag
```

- Which file: `-f`, then `$BEDROCK_ADMIN_CONFIG`, then `./bedrock.yaml`, then
  `~/.config/bedrock-admin/bedrock.yaml`. Flags win over environment variables, which win over the
  file.
- The `id` is required (`configure` asks for it). Each file is one setup; see
  [section 10](#10-the-id-several-setups-in-one-account).
  - It is lowercase letters and digits with optional single `-`/`_` separators: 1 to 20 letters
    and digits once the separators are stripped, starting and ending with a letter or digit.
  - The stripped form is the canonical id, used in every AWS resource name, IAM path, tag, S3 key
    and report key. So the AWS console shows the stripped form, and existing setups are unaffected.
  - The original spelling is kept as `display_id` in reports, the CLIs and the web app. Inputs
    accept either spelling and match on the canonical id.
- The user's name is derived from the email unless `name:` is set, at most 30 characters. It names
  the role (`bedrock-user-<id>-<name>`) and the budget (`bedrock-<id>-<name>`).
- The trigger is `limit_usd × pause_at_percent / 100`. Both are percentages on the budget, so the
  trigger follows the limit. `pause_at_percent` is 1 to 200. Forecast-based pauses and fixed-dollar
  thresholds are not offered: forecasts are noisy early in the month, and fixed amounts would not
  follow the limit.
- `models:` is optional.
  - When listed, personal roles may call only those models and the baseline models
    (`Config.AllowedModels`): each inference profile and its foundation model in every region
    (cross-region profiles route to several).
  - When empty, they may call any Claude model except Fable, any OpenAI model, and the baseline.
    `apply` still enables the baseline (personal roles can't enable a model themselves).
  - The baseline is `models.toml` in the repository, built into `bedrock-admin` and `bedrock` with
    `go:embed` (each release pins its copy), so the models the user CLI and Claude Code use always
    stay allowed: Claude Opus, Sonnet and Haiku 5.5 as `us.` and `eu.` profiles (an ID without a
    prefix gets both), and other providers' `us.` profiles. There is no `global.` baseline (it was
    there before v2.1.0), so outside the US and EU (`!config.Supported`), `configure` requires
    explicit models on a new file, `bedrock setup` prints a note, and `bedrock claude` falls back to
    the role's listed Claude models for that region (or `--model`). The policy allows the whole
    baseline, since the user CLI picks the prefix from each user's region, which can differ from the
    setup's.
  - Step 1.5 enables the baseline Claude models in both geographies, calling another geography's
    profiles from us-east-1 or eu-central-1 (`config.ModelRegion`), so users in either find them
    enabled; the other providers' `us.` models too (`Config.EnableModels`: the whole baseline).
    `bedrock-admin doctor` test-calls the same list, each from its region.
  - `configure`, `bedrock doctor` and `bedrock models` use what the user's region can call
    (`config.RegionModels`: the role's listed models of that geography, then
    `config.BaselineModels`, the region's `us.` or `eu.` entries). `export` drops the other
    geography's baseline entries, and `configure` fills `models:` in a new file with the region's.
    `bedrock claude` uses only the Claude ones (`config.ClaudeModels`) and refuses a non-Claude
    `--model`.
  - OpenAI models (`policy.IsOpenAI`: any `openai.*` foundation model ID, with any prefix or none)
    follow the Claude rules: listed ones go into `InvokeListedModelsOnly`, and an empty `models:`
    adds `InvokeOpenAIModels` allowing `foundation-model/openai.*` and `inference-profile/*openai.*`
    in any region.
  - `policy.PartnerModels` (the non-Claude, non-OpenAI entries of `models.toml`) also follow the
    Claude rules: `policy.AllowedModel` accepts their foundation model IDs with any prefix or none;
    listed ones go into `InvokeListedModelsOnly`, and an empty `models:` adds `InvokePartnerModels`
    allowing `foundation-model/<fm>` and `inference-profile/*<fm>` in any region.
  - Both cases also add `InvokeDefaultProject`, allowing `project/default` in any region: the
    Responses API on `bedrock-runtime` (Codex CLI's `amazon-bedrock-runtime` provider) authorizes
    `bedrock:InvokeModel` on the model and on the account's default project (checked against AWS:
    only `InvokeModel` is evaluated on the project; streaming is allowed there too). Not
    `project/*`: roles may not create projects, and the endpoint uses the default one. It is a
    separate `Sid`, so `policy.ListedModels` doesn't read it as a model. The pause and block denies
    use `Resource: "*"`, so they cover it. `bedrock-mantle` actions aren't granted.
  - A setup last applied by a bedrock-admin before v2.1.0, with `models:` listed and no `global.`
    IDs in it, gets a Step 1.5 warning that the `global.` Claude models leave its personal roles,
    with what users do (`account.NoGlobalBaselineVersion`, read from the Lambda's recorded version).
  - Listing another non-Claude/non-OpenAI model, another version of a partner model, or Fable is a config error. `policy.AllowedModel` is the only rule on
    what may be listed (its wording is `policy.AllowedModelsText`). The policy statements, budgets,
    usage and `Converse` test calls don't depend on the provider, so allowing other providers later
    means changing that rule.
  - `bedrock-admin models` lists the region's inference profiles from every provider. `--filter`
    keeps those whose ID or name contains a text, `--allowed` those personal roles may call, the USERS column marks what personal roles may
    call, and the REGIONS column shows where each allowed profile routes requests, from
    `GetInferenceProfile` (`any` for `global.` profiles, which AWS reports only as the calling
    region).
- `cost_export.tags` takes at most 49 tags (`config.MaxBucketTags`): S3 allows 50 on a bucket, and
  `bedrock-admin:id` is one.
- The full list of fields and defaults is in the
  [admin guide](admin-guide.md#2-create-bedrockyaml).

### Configuration and runtime actions

| | Configuration, in `bedrock.yaml` | Runtime actions, as commands |
| --- | --- | --- |
| What | Who has access, limit, pause and alert thresholds, budget email recipients, name, account settings | `pause`, `unpause` |
| Changed by | Editing the file, then `plan` and `apply` | Running the command |
| Lasts | Until the file changes | Until AWS Budgets, the monthly Lambda or another command changes it |
| Record | Git history | `--reason`, saved as tags on the role, plus CloudTrail |

Pause state is not in the file. The only way the file affects it is a change to the trigger (see
[limit changes](#limit-changes)). Urgent runtime actions skip review on purpose: they are temporary,
and the record is the role tag and CloudTrail. Pause overrides in the file (for example an
"unpaused until" date) were rejected: a date left in the file is easy to forget.

## 4. Account setup steps

`plan` and `apply` handle these steps, in this order, then the users.

| Step | Creates or checks | Why |
| --- | --- | --- |
| 1.1 | A CUR 2.0 cost export `bedrock-cur-<id>` with caller identity, and its private bucket `bedrock-cur-<account>-<id>` (writable only by Data Exports, with any `cost_export.tags`); with `cost_export.shared_with`, checks another setup's instead ([section 10](#10-the-id-several-setups-in-one-account)) | The only source of who made each call, including calls no budget sees. Cost Explorer can't group by caller. |
| 1.2 | The `bedrock-deny-<id>` policy (path `/bedrock/`) | The pause: one policy per setup that denies `bedrock:InvokeModel`, `InvokeModelWithResponseStream`, `CreateModelInvocationJob`, `CallWithBearerToken` and `bedrock-agentcore:InvokeGateway` (web search) |
| 1.3 | The pause SNS topic `bedrock-pause-<id>` | AWS Budgets publishes to this topic when a user crosses `pause_at_percent` (removing the 100-per-account Budget Actions quota and per-action daily fee). Its policy allows `sns:Publish` only from `budgets.amazonaws.com` for `bedrock-<id>-*` budgets in the account. |
| 1.4 | The Lambda `bedrock-monthly-unpause-<id>` (1024 MB), its SNS subscription to `bedrock-pause-<id>`, its monthly schedule (06:00 UTC on the 1st) and the daily schedule `bedrock-daily-<id>` (07:00 UTC); the Lambda and its two roles carry any `cost_export.tags` (schedules in the default group can't be tagged) | Pauses users on SNS threshold events (after re-verifying live spend via `DescribeBudget`); re-arms every pause of the id's users each month after saving a snapshot; runs a daily pause safety-net check, writes each user's daily usage file and, with `report:`, sends the central report. See [section 8](#8-the-monthly-lambda-snapshots-and-central-reports). |
| 1.5 | Data retention: the account's Bedrock data retention mode is `none` in every enabled region (or `data_retention.regions`), unless `data_retention.mode: unmanaged`. See [Step 1.5: data retention](#step-15-data-retention). | Users' prompts and completions are never retained, in whichever region they call |
| 1.5 | Model access: a first call to each model in `models:` and every baseline model (only those when `models:` is empty), from a region of the model's geography | Some models need a first call, from the account, before anyone can use them |
| 1.6 | The `iamPrincipal/owner` cost allocation tag is active | Budgets can only filter on active tags. It can be activated only after a personal role has made a Bedrock call, so it may wait up to a day after the first user starts. Only the management account can read and activate it; from a member account Step 1.6 is `ok` when a budget on the tag has spend or the cost export carries the tag, else a warning (`WARN` in `doctor`) that doesn't change the exit code. |
| 1.8 | Only with `web_search.enabled`: the web search gateway, its target and its role | Claude Code's built-in web search doesn't work on Bedrock. See [Step 1.8](#step-18-web-search). |
| 1.9 | Only when a user has `iam_user:`: the managed policy `bedrock-iam-users-<id>` (path `/bedrock/`) | Lets those IAM users assume a personal role and read their own tags, and denies their direct model calls. `apply` attaches it per user. See [IAM users](#iam-users). |

If an account step fails, `apply` skips the users. Step 1.6 shows "waiting for first use" until
the tag can be activated. `apply` exits 2 while something is pending, and refuses before modifying
any AWS resources when an account-setup step has a `Conflict` (for example, pointing at another
setup's cost export or bucket without `shared_with`). Blocking direct model calls needs the org admin and is
[its own command](#blocking-direct-model-calls-bedrock-admin-block).

### Blocking direct model calls: `bedrock-admin block`

Without a block, anyone whose permission set allows Bedrock can call models from their SSO role,
outside any budget or pause. The block is a deny on every SSO role except the admins' permission
sets (`BedrockAdmin` and `AWSAdministratorAccess` by default; `AWSAdministratorAccess` is exempt
because it can create IAM roles anyway, while `AWSPowerUserAccess` stays blocked). Both ways to
apply it are managed from the Organizations management account (or a delegated admin): a service
control policy (SCP), or an inline policy on the permission sets. Setup admins have account-level
rights only, so the block is not a step of `plan` and `apply` (it was Step 1.7; the number is kept
free) but its own command group:

1. `block policy` writes `bedrock-block-policy.json` (default; `-o`) and prints instructions for the
   org admin, for both methods. `--account` defaults to the profile's account and repeatable
   `--admin-permission-set` defaults to `BedrockAdmin` and `AWSAdministratorAccess`. When run
   against the profile's account, it reads the account's `AWSReservedSSO_*` roles and refuses if
   none of the exempt sets exist in the account, or warns if the caller's own SSO set is not exempt.
2. The org admin runs `block apply --account <account> --method scp|permission-set`, or makes the
   same change by hand. Before changing anything, both methods check IAM Identity Center
   (`ListInstances`, `ListPermissionSetsProvisionedToAccount`, `DescribePermissionSet`; `--sso-region`
   and `--instance-arn` pick the instance) and refuse if none of the exempt permission sets are
   provisioned to `--account`:
   - `scp`: creates or updates the SCP `bedrock-personal-role-only-<account>` (compacted, as SCPs
     are limited to 5,120 characters) and attaches it to the account. Preferred: it covers every
     permission set, including future ones. It refuses the management account, where SCPs have no
     effect.
   - `permission-set`: merges the deny into the inline policy of every permission set provisioned
     to the account except `--admin-permission-set`, then re-provisions each to that account and
     waits for it. An inline policy applies in every account the set is provisioned to, so the
     statement carries `StringEquals aws:PrincipalAccount` with the accounts blocked so far; a
     later run for another account adds it to the list (or updates the statement if the exempt sets
     changed). `--user-permission-set` also adds `sts:AssumeRole` on `role/bedrock-users/*` to the
     named sets.

   It confirms first unless `--yes`; `--dry-run` only shows the changes.
3. `block status` reads the inline policy of each `AWSReservedSSO_*` role in the account and shows,
   per permission set, whether it carries the deny (`yes`, `no` or `exempt` for each admin set) and
   allows assuming personal roles. The exempt sets are detected from an existing deny (both single-
   and multi-set `ArnNotLike` entries), or taken from repeatable `--admin-permission-set`.
   `doctor`'s `direct model calls` check warns (without failing) while a set lacks the deny. SCPs
   can't be read from a member account, so neither sees an SCP.

The `block_direct_calls` key of older files is ignored with a warning, and `configure` drops it.

The policy:

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Sid": "BedrockOnlyViaPersonalRole",
    "Effect": "Deny",
    "Action": ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream",
               "bedrock:CreateModelInvocationJob", "bedrock:CallWithBearerToken",
               "bedrock:InvokeAgent", "bedrock:InvokeFlow", "bedrock:RetrieveAndGenerate"],
    "Resource": "*",
    "Condition": {
      "ArnLike": {"aws:PrincipalArn":
        "arn:aws:iam::*:role/aws-reserved/sso.amazonaws.com/*/AWSReservedSSO_*"},
      "ArnNotLike": {"aws:PrincipalArn": [
        "arn:aws:iam::*:role/aws-reserved/sso.amazonaws.com/*/AWSReservedSSO_BedrockAdmin_*",
        "arn:aws:iam::*:role/aws-reserved/sso.amazonaws.com/*/AWSReservedSSO_AWSAdministratorAccess_*"
      ]}
    }
  }]
}
```

The users' permission sets must also allow `sts:AssumeRole` on `role/bedrock-users/*`. The personal
role trusts the account root, so the SSO role needs that permission itself. That is also an org
admin change: `block status` shows it (`AdministratorAccess` and `PowerUserAccess` count as
allowing it) and `block apply --user-permission-set` adds it. Removing a deny that is in place is
done by hand.

The deny doesn't cover:

- Users who can create IAM users, roles, access keys or long-term Bedrock API keys, or pass roles
  to Lambda or EC2. Keep these rights out of users' permission sets.
- Admin-level permission sets, which can remove the deny. The untracked section of `usage` is the
  safety net.

The real checks are end to end: `user-access.robot` makes a direct SSO call and expects a deny, and
`usage` lists any spend from SSO roles.

### Step 1.5: data retention

- Bedrock keeps one data retention mode per account and region (`none`, `default`, `aws_review`,
  `provider_data_share`, or `inherit` before anyone sets it); a project can override it. The item
  runs before the model items, so the first calls already run under `none`.
- Regions: `data_retention.regions`, else the account's enabled regions from the Account API's
  `ListRegions` (`ENABLED`, `ENABLED_BY_DEFAULT`). Without `account:ListRegions` the item is info,
  asking for `regions:`. It reads each region's mode with `GetAccountDataRetention`, eight at a
  time; a region without a Bedrock endpoint (DNS not found, with a client that doesn't retry it) is
  skipped unless listed, and one it can't read is a warning.
- `inherit` is set to `none`. Another mode is a conflict, since someone chose it on purpose (for
  example `aws_review` for Claude Fable); `apply` never replaces it, and the status says how to set
  `none` by hand or leave the region out of `regions:`. `mode: unmanaged`, the only mode, skips the
  item with a warning on every `plan` and `doctor`.
- A model whose call region (`config.ModelRegion`) it turns to `none` gets a test call in Step 1.5,
  so one that refuses `none` fails in `apply`, not for users; `doctor` tests every model.
- The mode is account-wide, so setups in one account share it. Apply records a set `data_retention:`
  in the Lambda's `DATA_RETENTION` (for `export`), and the central report carries a summary (`none
  in every region`, `none in <regions>` or `unmanaged`). An SCP denying
  `bedrock:PutAccountDataRetention` unless `bedrock:DataRetentionMode` is `none` enforces it
  org-wide (central admin guide).

### Step 1.8: web search

Claude Code's `WebSearch` tool is a server-side Anthropic API tool, which Bedrock doesn't offer.
Bedrock AgentCore offers Web Search as a gateway connector instead: an MCP server, with IAM (SigV4)
inbound auth, that Claude Code reaches through AWS's local `mcp-proxy-for-aws`. IAM auth needs no
identity provider, and calls are signed with the user's personal role, so pausing works the same as
for models.

| Resource | Name | Notes |
| --- | --- | --- |
| Role | `bedrock-web-search-gateway-<id>` (path `/bedrock/`) | Trusts `bedrock-agentcore.amazonaws.com` for the setup's gateway. May call only `InvokeWebSearch` on the Web Search tool (and `InvokeGateway`). No model or data access. |
| Gateway | `bedrock-web-search-<id>` | MCP, `AWS_IAM` authorizer, tagged with the `id`. Its ID and URL are generated. |
| Target | `web-search` | Connector `web-search`, version pinned in `bedrock-admin`, credentials from the gateway role, `exclude_domains` as its domain filter. The MCP tool is `web-search___WebSearch`. |

- Personal roles: with web search on, `bedrock-invoke` also allows `InvokeGateway` on
  the setup's gateway (`gateway/bedrock-web-search-<id>-*` in the region: AgentCore adds a random
  suffix to the name), and `ListGateways`/`GetGateway` so `bedrock claude` and `bedrock doctor` can
  find the URL. They look in the profile's region, then in each web search region
  (`config.WebSearchRegions`), since a user's region can differ from the setup's, and use the
  gateway's region (from its URL) for the MCP proxy's `--region` and the test calls. The
  wildcard keeps the policy fixed before the gateway exists. With it off, the
  statements go away.
- `bedrock-deny-<id>` always denies `InvokeGateway`, so the pause covers search whether web search is on
  or not, and the pause policy doesn't change with the setting.
- Gateway and target creation are asynchronous; `apply` waits for `READY` (2 minutes at most) and
  retries creation while the new role propagates. A `FAILED` gateway or target is a conflict: turn
  web search off, apply, then on again.
- Turning it off deletes the target, then the gateway, then the role. `uninstall` does the same.
- Only `us-east-1`, `eu-west-1` and `ap-northeast-1` offer Web Search; the config is rejected
  elsewhere.
- `bedrock claude` tests one search (one signed MCP `tools/call`, less than $0.01) and prints the
  MCP server for `claude mcp add-json --scope user` and the desktop app, with `mcp-proxy-for-aws`
  pinned to a tested version (it runs with the user's credentials). `bedrock doctor` warns when `uvx`
  is missing (only Claude Code needs it) and makes a free `tools/list` call; on a 401 it compares the
  gateway's `Date` header with the local clock, as clock skew is the usual cause.
- Searches cost $7 per 1,000. This is a real cost that the setup doesn't manage: it manages only
  Bedrock model spend. The cost export records no caller and no `iamPrincipal/owner` tag on
  AgentCore rows (checked 2026-10), so personal budgets and the pause never count searches.
  `usage` lists them as untracked spend labelled `web search (AgentCore)`.

## 5. Personal roles

Each user gets one role per setup, `bedrock-user-<id>-<name>`, under the path `/bedrock-users/<id>/`.

| Property | Value | Why |
| --- | --- | --- |
| Tag `owner` | The user's SSO email | Billing records it on every call as `iamPrincipal/owner`; the budget filters on it |
| Tag `product` | The user's `product`, else `product` from the file | Charge spend to a team or product |
| Tag `bedrock-admin:id` | The file's `id` | Ownership (see [section 10](#10-the-id-several-setups-in-one-account)) |
| Inline policy `bedrock-invoke` | Call and stream the models in `models:` and the baseline, or any `anthropic.claude-*`, `openai.*` and partner baseline foundation model and inference profile when empty; call the account's default project (`project/default`, for the Responses API); list and read models; deny the Claude Fable family; read the user's own budget (`ViewBudget`, notifications/subscribers, and legacy budget actions during migration), the role itself (`GetRole`, `ListRoleTags`, `GetRolePolicy`) and its own daily usage files (`s3:GetObject` on `<cost export bucket>/bedrock-admin/usage/<id>/<role>/*`, `s3:GetBucketLocation` on the bucket, `s3:ListBucket` limited to that prefix so a file not written yet is "not found" rather than "access denied") | Bedrock only, allowed models only; `bedrock usage` sees nobody else's spend, `bedrock models` nobody else's models |
| Tag `bedrock-admin:usage` | `s3://<cost export bucket>/bedrock-admin/usage/<id>/<role>/` | Where `bedrock usage` finds the daily usage files |
| Max session | 1 hour | The limit for role chaining |

### Trust policy

The role trusts the account root, with three conditions that must all hold:

```json
{
  "Effect": "Allow",
  "Principal": {"AWS": "arn:aws:iam::111122223333:root"},
  "Action": "sts:AssumeRole",
  "Condition": {
    "ArnLike":      {"aws:PrincipalArn": "arn:aws:iam::111122223333:role/aws-reserved/sso.amazonaws.com/*/AWSReservedSSO_*"},
    "StringLike":   {"aws:userid": "*:achen@example.com"},
    "StringEquals": {"sts:RoleSessionName": "achen@example.com"}
  }
}
```

- `aws:PrincipalArn`: only SSO roles may use this statement, not IAM users or other roles, and not
  another personal role. IAM users get their own statement, below.
- `aws:userid`: Identity Center sets the part after the colon to the user's SSO email. The caller
  can't choose it.
- `sts:RoleSessionName`: the session name must be the email, so the caller ARN of every call ends
  in the email, in CloudTrail and in the cost export.

### IAM users

With `iam_user: <name>` on a user, the trust gets a second statement (Sid `IAMUser`), and the SSO
statement stays, so the user may use either:

```json
{
  "Sid": "IAMUser",
  "Effect": "Allow",
  "Principal": {"AWS": "arn:aws:iam::111122223333:root"},
  "Action": "sts:AssumeRole",
  "Condition": {"StringEquals": {
    "aws:PrincipalType": "User", "aws:username": "dlee-bedrock",
    "sts:RoleSessionName": "dlee@example.com"}}
}
```

- The IAM user is created by the admin, outside `bedrock-admin`; `apply` never creates or deletes
  IAM users or keys. `aws:username` is case-sensitive, so `plan` warns when the name differs in case.
- `apply` attaches the Step 1.9 policy `bedrock-iam-users-<id>` to the IAM user: `sts:AssumeRole`
  on the id's personal roles (each trust admits only its own IAM user), `iam:ListUserTags` on itself,
  and the same deny as `bedrock-admin block`, so the access key can't call models directly. This
  needs no org admin. It is one managed policy rather than an inline one per user, so removals are
  found with `ListEntitiesForPolicy`.
- It tags the IAM user like the personal role, `owner=<email>`, `product` and `bedrock-admin:id`, so
  the budget's `iamPrincipal/owner` filter counts the IAM user's direct Bedrock calls, the same as an
  SSO user's role. Billing records IAM principal tags only on Bedrock line items, so the IAM user's
  other AWS spend never reaches the budget. `bedrock configure access-key` writes the key to
  `~/.aws/credentials` as profile `bedrock-key`, and `bedrock setup --source-profile <key profile>`
  reads the email from the `owner` tag (or `--email`). The line `apply` prints is
  `bedrock configure access-key && bedrock setup ... --source-profile bedrock-key --default-region <setup region>`;
  `--default-region` is used only when neither `--region` nor the key profile sets one. `export`
  rebuilds `iam_user:` from the tags. `usage` counts lines of an IAM user tagged with a user's
  `owner` as that user's.
- The personal role's `IAMUser` trust statement lists the IAM user (`aws:username`), so the Lambda
  and CLI discover it from the role and attach/detach `bedrock-deny-<id>` on both the role and the
  IAM user. `apply` updates the trust policy in place and, when the user is paused, attaches or
  detaches the deny itself. `pause`/`unpause` and the Lambda act on those IAM users too. The Lambda
  role (Step 1.4) may `iam:AttachUserPolicy`/`DetachUserPolicy` only for the deny policy and only
  on IAM users tagged `bedrock-admin:id=<id>`.
- Removing `iam_user:` (or the user) detaches the policy and any pause, removes the tags and removes
  the IAM user from the role's trust policy, with `--yes`. The
  policy is deleted when no user has `iam_user:` left; `uninstall` detaches it from every user and
  group first.

### The user CLI

Each `bedrock` command does one thing; the [user guide](user-guide.md) has the steps.

- **Profiles.** `bedrock setup` writes an AWS profile that uses the SSO profile as `source_profile`
  and sets `role_session_name` to the SSO email. Profile creation stays out of `setup`:
  - With `sso:` in `bedrock.yaml`, the line `apply` prints starts with
    `bedrock configure sso --start-url ... --sso-region ... --account ... [--role ...] --region ... &&`.
    It creates or reuses the SSO profile (`bedrock-sso`) and signs in through the SSO OIDC device
    flow, like `aws configure sso`, so no user needs the AWS CLI.
  - `bedrock-admin configure sso` creates the admin's SSO profile (`bedrock-admin`) the same way;
    `bedrock-admin configure` only reads it.
  - `bedrock login` and `bedrock-admin login` only sign in again. `bedrock whoami` and
    `bedrock-admin whoami` replace `aws sts get-caller-identity`.
- **`setup`** first assumes the role once and, if that's denied (a wrong `--id`, or a user not
  onboarded yet), writes nothing. Without `--id` or `--role-arn`, it reuses the existing profile's
  role: the id when the ARN is `/bedrock-users/<id>/bedrock-user-<id>-...`, else the ARN.
  `bedrock doctor` checks each part and prints its fixes as that command
  (`bedrock setup --id <id> --yes`).
- **`claude`** runs `claude -p` once with the profile, in a temporary empty `CLAUDE_CONFIG_DIR`
  (no tools, MCP servers, hooks or plugins), to show it works. It then prints the Claude Code
  settings (the `env` block, and `awsAuthRefresh` when the source profile signs in with SSO; an
  access key profile needs none) and the values for the Claude desktop app's Amazon Bedrock settings
  (region, profile, AWS CLI path, model list). It never writes Claude Code's settings: the user adds
  them, or uses `/setup-bedrock`.
- **`usage`** reads, with the personal role, the user's own budget (spend, forecast, the pause
  threshold from its SNS notification) and pause state (the role's pause tags and budget
  notification, falling back to a legacy budget action before migration). The
  budget name comes from the profile's `role_arn`. It doesn't read the cost export, which holds
  everyone's spend: the spend per day and per model comes from the role's own daily usage file
  (see [Daily usage](#daily-usage)), found through the role's `bedrock-admin:usage` tag. `--days N`
  (1–62, default 14) picks the days; `--month YYYY-MM` shows one month's file without the budget.
- **Models.** The user CLI embeds the same `models.toml`. `bedrock models` reads the role's own
  `bedrock-invoke` policy (`policy.ListedModels`) and lists the allowed models the profile's region
  can call (`config.CallableModels`); when the policy allows any Claude model, or the role predates
  `GetRolePolicy`, it lists the region's baseline models. `bedrock doctor` tests the region's
  baseline models (`config.BaselineModels`), and `bedrock claude` takes its Opus, Sonnet and Haiku
  from them (`config.ClaudeModels`).

## 6. Budgets and the pause

Each user has a monthly cost budget, `bedrock-<id>-<name>`:

- Limit: `limit_usd`. Filter: the cost allocation tag `iamPrincipal/owner` equals the user's email.
  Metric: unblended cost.
- One email notification on actual spend for each `alert_at_percent`, sent to the budget's email recipients.
- One SNS notification on actual spend at `pause_at_percent`, subscribed to the setup's pause SNS
  topic `bedrock-pause-<id>` (merged with the email alert notification when `pause_at_percent` equals
  an `alert_at_percent`). The subscribed Lambda re-verifies live spend via `budgets:DescribeBudget`
  and attaches `bedrock-deny-<id>` to the user's role (and any managed IAM users).
- Recipients are the primary `notify` address (the owner by default), plus the combined
  `defaults.additional_notify_emails` and per-user `additional_notify_emails` lists. Deduplication
  is case-insensitive, and validation caps the effective list at 10 email recipients, including
  the primary. With neither list set, only the primary receives email.

`apply` updates the limit and notifications in place. Existing setups using legacy AWS Budget
Actions are migrated automatically by `apply` without `--yes` (preserving any active pause or
off-for-month state via role tags before deleting the legacy action, then removing
`bedrock-budget-actions-<id>` once no legacy actions remain).

The pause is a deny, so it wins over the role's allow and takes effect within seconds, including in
running sessions. The user sees `AccessDeniedException ... explicit deny`.

`bedrock-admin pause` attaches `bedrock-deny-<id>` to the role directly and tags the role with
`bedrock:paused-by`, `bedrock:paused-at` and `bedrock:pause-reason`. `unpause` records
`bedrock:unpaused-by`, `-at` and `-reason`. Every change is also in CloudTrail.

## 7. Pause states and limit changes

Pause state lives in tags on each user's personal role, plus the budget's SNS pause notification.
The pause Lambda, `pause`/`unpause`, the monthly Lambda and, in one case, `apply` change it.

| State | Recorded as | Meaning | Shown as |
| --- | --- | --- | --- |
| Armed | Pause SNS notification on budget; no pause/off tags | Access on; pauses at the trigger | `armed` |
| Paused (over the limit) | `bedrock:budget-paused-at` tag; `bedrock-deny-<id>` attached | Lambda attached `bedrock-deny-<id>` | `PAUSED (date)` |
| Paused by hand | `bedrock:paused-by` tag; `bedrock-deny-<id>` attached directly | An admin paused them; wins over budget state | `PAUSED by hand (date: reason)` |
| Off for the month | `bedrock:unpaused-for-month=<YYYY-MM>` tag | Access on; won't pause again this month | `off until <1st>` |

| Event | From | To |
| --- | --- | --- |
| Spend reaches the trigger (SNS event or daily safety net) | Armed | Paused (over the limit) |
| `pause` | Any | Paused by hand |
| `unpause` | Paused by hand | Back to the budget state (usually armed) |
| `unpause` | Paused (over the limit) | Off for the month |
| `unpause` | Armed or off | Unchanged ("not paused", exit 0) |
| `apply` raises the trigger above spend | Paused (over the limit) | Armed, at the new trigger |
| `apply`, any other change | Any | Unchanged |
| Monthly Lambda on the 1st | Paused (over the limit) or off | Armed (snapshot saved first) |
| Monthly Lambda on the 1st | Paused by hand | Unchanged |

Why `unpause` turns the pause off for the month instead of re-arming it: re-arming would pause the
user again within hours, because their spend is already over the trigger.

### Limit changes

What `apply` does when `limit_usd` or `pause_at_percent` changes depends on the state. What matters
is the new trigger. "Spend" is the actual spend AWS Budgets reports, the figure that triggers the
pause.

| State before | Change | `apply` does | `plan` notes |
| --- | --- | --- | --- |
| Armed | Any | Updates the limit; the pause fires at the new trigger | |
| Armed | New trigger at or below spend | Same; the pause fires on the next budget update or daily safety-net run | `warning: spent $X, will be paused` |
| Paused (over the limit) | New trigger above spend | Updates the limit, unpauses and re-arms at the new trigger | `paused → unpaused, spent $X` |
| Paused (over the limit) | New trigger at or below spend | Updates the limit; stays paused | `still over: spent $X, stays paused` |
| Paused by hand | Any | Updates the limit; stays paused | `paused by hand, unchanged` |
| Off for the month | Any | Updates the limit; stays off until the 1st | `pause off until <1st>, unchanged` |

- The unpause detaches `bedrock-deny-<id>` and clears `bedrock:budget-paused-at`. It records
  "limit raised to $X in bedrock.yaml" as the reason on the role.
- Billing lags 3 to 16 hours, so more spend may arrive after the unpause. If it passes the new
  trigger, the user is paused again, which is intended.
- There is no option to skip the unpause: the file is the source of truth for limits. To keep
  someone paused anyway, use `pause --reason`, which `apply` leaves alone.
- Removing a user and adding them back creates a new, armed budget pause notification. Removals need `--yes`.

## 8. The monthly Lambda, snapshots and central reports

A Go Lambda, `cmd/monthly-unpause`, handles three triggers for its setup `id`:

- **SNS pause events** from `bedrock-pause-<id>`: parses the budget name from the SNS notification,
  verifies the `bedrock-<id>-` prefix, re-verifies live spend against `pause_at_percent` via
  `budgets:DescribeBudget`, and idempotently attaches `bedrock-deny-<id>` and tags
  `bedrock:budget-paused-at` (unless `bedrock:unpaused-for-month` matches the current UTC month).
- **Monthly reset** at 06:00 UTC on the 1st of each month (EventBridge Scheduler,
  `cron(0 6 1 * ? *)`), discovering users from `/bedrock-users/<id>/` roles tagged
  `bedrock-admin:id=<id>` and `DescribeBudgets`:
  1. It saves a snapshot of the month that just ended.
  2. It detaches `bedrock-deny-<id>` and clears `bedrock:budget-paused-at` /
     `bedrock:unpaused-for-month` for every budget-paused or off user.
  3. It leaves pauses by hand alone. They last until an admin runs `unpause`.
- **Daily run** at 07:00 UTC (schedule `bedrock-daily-<id>`, input `{"action":"daily"}`): runs a
  pause safety-net check for any armed user whose live spend is already at or above their trigger,
  writes each user's daily usage file, and (with `report:`) writes the central report; see
  [Daily usage](#daily-usage).

The Lambda uses the `provided.al2023` runtime on arm64. It shares the pause, re-arm and snapshot
code with the CLI. It is built by `go generate` and embedded in the `bedrock-admin` binary with
`go:embed`, and `apply` creates or updates it (Step 1.4). `plan` compares the deployed code's
SHA-256 with the embedded one and shows an update when they differ, so upgrading the CLI and running
`apply` upgrades the Lambda. A binary built without `go generate` (for example by `go install`) has
no Lambda code, and Step 1.4 shows a conflict.

### Snapshots

AWS Budgets keeps no history of limits or pause states, so the Lambda saves one before it re-arms:
`s3://<bucket>/<snapshot_prefix>/YYYY-MM.json` in the cost export bucket (default prefix
`bedrock-admin/snapshots`, or `bedrock-admin/snapshots-<id>` for a setup with
`cost_export.shared_with`, a sibling folder the owner's Lambda can't write). The Lambda's role may write only there; the bucket is in the same
account, so the bucket policy needs no change.

| Field | Content |
| --- | --- |
| `month`, `taken_at`, `account` | Which month, when, which account |
| `users[]` | `email`, `name`, `budget`, `role`, `product`, `limit_usd`, `pause_at_percent`, `trigger_usd`, `state`, and for a pause, `paused_at`, `paused_by` and `reason` |

`bedrock-admin usage --month YYYY-MM` uses the snapshot for past limits, pause states and products
(the role's `product` tag). Without one, limits and products come from the file and pause state is
unknown; a snapshot without `product` takes it from the file too.

### Daily usage

The daily run reads the month's cost export (Parquet, as in [section 9](#9-usage-and-untracked-spend)),
then, for the current month and, on the 1st and 2nd, the month before:

1. For every personal role of the id, it writes
   `s3://<cost export bucket>/bedrock-admin/usage/<id>/<role>/YYYY-MM.json` (`internal/usage.UserFile`):
   `month`, `updated_at` (when the run wrote it), `export_as_of` (the newest line's hour), and the
   role's spend per day (only days with spend) and per model. The role reads only its own prefix
   (tag `bedrock-admin:usage`), so `bedrock usage` shows the days without Cost Explorer or any access
   to the export. Offboarding deletes the prefix with the role; `uninstall --delete-data` deletes it
   with the bucket.
2. With `report:`, it writes the setup's fleet usage to the central bucket (below), then sends the
   report.

`bedrock usage` says how old its data is, since a user near the pause could otherwise trust stale
numbers. It shows the budget's `LastUpdatedTime` and the file's `export_as_of` with their age, and
warns when the budget is over 24 hours old (AWS refreshes budgets up to three times a day, so that is
two missed refreshes; a guess, to tune with real data) or this month's file `updated_at` is over 48
hours old (a missed daily run, as `fleet.UsageFreshness`). It doesn't warn on an old `export_as_of`:
the newest model call of a quiet setup can be days old.

The Lambda's role gets `s3:GetObject` and `s3:ListBucket` on the export prefix and `s3:PutObject` on
`bedrock-admin/usage/<id>/*`. A user's days from the export's newest day on are partial: AWS adds
spend up to a day late.

### Who has set up

`bedrock-admin users` (`internal/fleet.Collect`) lists the id's onboarded users (personal roles under
`/bedrock-users/<id>/` tagged `bedrock-admin:id=<id>`) with their pause state and the IAM `RoleLastUsed` date of each role. `bedrock setup`
uses the role, so a date means the person has set up; AWS updates it with up to about 4 hours of
delay. Users in the file without a role show `not applied`. `--commands` prints each applied user's
setup command again (`users.SetupCommand`, the same line `apply` prints when it onboards them).

### Central reports

Optional, for one central admin following many setups, possibly in many accounts. The tool assumes
no vendor: the central admin ([central admin guide](central-admin-guide.md)) creates the bucket in
their own account with `bedrock-fleet init` and gives the `report:` section to the setups'
admins.

Two tiers read the bucket, each with least privilege. A setup's admin is not one of them: their
setup writes its own reports but can't read the bucket. They see their own setup with `bedrock-admin
usage` (its own cost export), and the central admin can make a group of their account (`fleet group
add <name> --member <account>`) for a combined fleet view, or, in the web app only, map their IAM
role to the account (`fleet account set`, below).

| Tier | Reads | Through | Writes |
| --- | --- | --- | --- |
| Group admin (a group's reader) | The group's members' reports and usage, and the group's file | The group's access point `bedrock-<group>` and its policy | Nothing |
| Global (central) admin | Everything | The bucket's account | Everything, and the groups |

- **Bucket** (`fleet init`, in the central admin's account): public access blocked,
  `BucketOwnerEnforced`, versioning on, SSE-S3, no lifecycle (reports are kept).
  - The bucket policy allows `s3:PutObject` on `arn:aws:s3:::<bucket>/${aws:PrincipalAccount}/*`
    to principals of one organization (`aws:PrincipalOrgID`, default: the caller's, read with
    `DescribeOrganization`) or to listed accounts, and no reads to them (one read path less to
    secure: a setup's own view is `usage`). Setups can't read or list the bucket, or write another
    account's prefix. It denies requests without TLS.
  - It delegates `s3:GetObject` and `s3:ListBucket` to the owner's access points (Principal `*`
    with `s3:DataAccessPointAccount` = the owner, AWS's delegation pattern). Across accounts only an
    access point policy can grant through it, while in the owner's account an IAM policy can too, so
    each access point policy denies the rest.
  - `fleet init` refuses a bucket tagged `bedrock-admin:id` (a setup's cost export bucket), and tags
    its bucket `bedrock-admin:report-bucket`. Without `--bucket`, `fleet init` and `fleet report`
    list the account's buckets (`ListBuckets`, `GetBucketTagging`) and use the one tagged bucket, in
    its own region; with several they ask for `--bucket`. With none, `fleet init` creates
    `bedrock-reports-<account>` (in `--region`, else the profile's region, else the region of the
    file given with `-f`) and `fleet report` stops.
  - `fleet` reads a `bedrock.yaml` only when `-f` is given, and takes only its `profile:` and
    `region:`.
- **Fleet groups** (`internal/fleet.Group`, schema 1, `bedrock-fleet group`): the single source of
  truth is `s3://<bucket>/_groups/<group>.json`: name, members (an account, for all its setups, or
  `account/id`), readers (IAM role or user ARNs, checked: 12-digit account, no wildcard; also the
  group's admins in the [web app](#fleet-web-app)) and the access point ARN. Setup members are
  stored with the canonical id (`fleet.ParseMember`), whatever spelling was given.
  - Each group has one access point, `bedrock-<group>`, in the bucket's account and region, public
    access blocked, no tags. Its policy allows the readers `s3:GetObject` on `<account>/*` (account
    members) or `<account>/<id>.json` and `<account>/<id>/usage/*` (setup members) and on
    `_groups/<group>.json`, and `s3:ListBucket` with `s3:prefix` limited to those prefixes.
  - It also denies everyone (`Principal` `*`) any other `s3:GetObject` (`NotResource`) or
    `s3:ListBucket` (`StringNotLike` on `s3:prefix`) through the access point, since a principal of
    the bucket's own account needs no policy grant. Without readers only the denials stay.
  - `group add` merges into the group. `group remove` takes entries away or, with none, deletes the
    access point and then the file. Both build a plan (`--dry-run`, `--yes`) like `fleet init`.
  - `fleet init` reconciles every group's access point and policy with its file: drift is put back,
    a `bedrock-*` access point of the bucket with no group is deleted, and an unreadable group file
    is a problem whose access point is left.
  - `group add` refuses a bucket whose policy lacks the delegation statement (run `fleet init`), and
    an access point of the name on another bucket.
- **Discovery**: the central admin lists the groups (`fleet group list`, `show`, `fleet report --by
  group`: one line per group with members, installed setups, onboarded and active users and
  spend; a setup counts in each of its groups) and gives readers the access point ARN, which
  `group add` prints with the reader's IAM needs. A reader runs `fleet group use <ARN>`: it reads
  the group file through the access point and saves `{name, access point}` as the default in
  `~/.config/bedrock-admin/fleet-groups.json` (0600). Their `fleet group list` shows the saved
  groups and whether each is still readable; `fleet report --group` (shell completion: saved
  groups, and the bucket's for the owner) switches.
- **Report** (`internal/fleet.Report`, schema 1): `s3://<bucket>/<account>/<id>.json`.
  - It holds the id (and `display_id`, the spelling with separators), region, `bedrock-admin`
    version, default product, status (`active`, `uninstalled` or `moved`, with `moved_to`), source
    (`apply`, `lambda`, `uninstall` or `move`), time, default limit, pause and alert percentages,
    `models:`, web search, the `data_retention:` summary, and `shared_with` and `export_readers`
    for a shared cost export.
  - Counts: users (onboarded, set up, paused, with an IAM user), the month and the sum of the id's
    budgets' actual spend, and the same counts and spend per product (the product tag on each
    user's role, else the setup's).
  - `include_emails`, and unless it is false, each user's email, personal role name (so a user
    signed in to the web app finds their own row), kind, product, set up, paused, budget spend and
    limit, per-user overrides (`pause_at_percent`, `alert_at_percent`, `notify` when they differ
    from `defaults`), regions called from, and `applied_by` (up to 5 recent `apply`/`move`/`uninstall`
    callers: STS session name or IAM user name, canonical role/user ARN, timestamp and CLI version;
    newest first, deduplicated by identity, carried in `REPORT_SETUP` with idempotent timestamp
    comparison on no-op applies, informational only and never used for access control). In the web
    app, `data.Snapshot.For` strips `applied_by` server-side per report unless the report is covered
    by global or group access, so account admins, setup admins and Bedrock users never receive it in
    HTML, JSON or CSV.
  - `baseline_models` (the version's built-in `config.BaselineAllGeos()` models allowed alongside
    `models:`; omitted from the Lambda's `REPORT_SETUP` env var and filled in by `monthly-unpause`
    from its own compiled `models.toml`) and `config` (`{applied_at, yaml}` snapshot of the
    effective `bedrock.yaml`, with emails redacted when `include_emails: false`). To keep Lambda
    environment variables well under AWS's 4 KB ceiling even with 100+ users, `apply` writes the
    config snapshot to `<snapshot_prefix>/config.json` in the setup's own cost-export bucket and
    `LambdaPermissions` grants `s3:GetObject` on that single key when central reporting is on (the
    central bucket remains write-only). In the web app, `data.Snapshot.For` strips `config`
    server-side for every non-global caller (group, account, setup-admin, and user tiers).
  - `include_emails` defaults to true (`config.Report.Emails`); it was false before, so an upgraded
    setup starts sending emails on its next `apply`. `REPORT_SETUP` always carries `include_emails`,
    so `export` can tell an explicit `false` (kept) from an older Lambda's missing one (left unset,
    the new default). New fields are additive: the schema stays 1.
- **Fleet usage** (`internal/usage.FleetUsage`, schema 1):
  `s3://<bucket>/<account>/<id>/usage/YYYY-MM.json`, rewritten by the daily run.
  - `month`, `as_of` (the newest charge's hour), `updated_at` (when the run wrote it) and
    `export_at` (when AWS last wrote the export it read).
  - Per day, the active users (at least $0.01 that day) and tracked spend, overall and per product.
  - Per product, the month's active users, onboarded users and tracked spend, and its split by
    region called from and by model. The product is the role's `product` tag, else the setup's.
  - With `include_emails` (the default), also `people`: each user's personal role name
    (`bedrock-user-<id>-<name>`), month's tracked spend, days and models, for the web app's My
    usage. Without it, nothing per person.
- **Senders**:
  - `apply` after a run with no failures, `uninstall` (status `uninstalled`) and `move` (status
    `moved`, on the old id), with the admin's credentials; a failure is a warning.
  - The Lambda, in its daily run (`bedrock-daily-<id>`, input `{"action":"daily"}`;
    `{"action":"report"}` sends only the report). `apply` passes it the setup part as the
    `REPORT_SETUP` environment variable (`fleet.Setup` as JSON) and grants its role `s3:PutObject`
    on `<bucket>/<account>/*`, plus `iam:GetRole` on the id's personal roles.
  - With `report:` removed, `apply` removes the variable and the permission; the daily schedule
    stays for the users' files. `apply` deletes the old `bedrock-daily-report-<id>` schedule of
    earlier versions.
- **Reading**: `fleet report` resolves its tier first, then every view works the same on the scope
  (`fleet.Scope`: prefixes to list and keys to read).
  - The bucket's owner (the profile's account has the tagged bucket, or may list all of
    `--bucket`) reads it all, or with `--group` what that group sees. Without `--bucket` anyone else
    reads their default saved group through its access point (the client in the access point's
    region, the ARN as the bucket). With `--bucket`, a denied list of the whole bucket is an error
    pointing a setup's admin to `bedrock-admin usage` and to a group for a fleet view.
  - Reads run with bounded concurrency (8). A key or prefix that can't be read is a problem listed
    under the table, not a failure, so one bad member doesn't hide the others. S3 answers 403 for a
    missing key without `s3:ListBucket`, so that reads as "not reported yet, or not readable".
  - It lists the latest report of each setup. It skips `_groups/`, objects whose content doesn't
    match their key, and keys below `<account>/<id>/`.
- **The setup table** shows counts, never users, so its length grows with setups, not users.
  - A summary block comes first (`fleet.SummarizeFleet`): the month's tracked spend, forecast and
    the compare month to date; active, onboarded, near-limit and paused users; setups, accounts,
    regions called from, stale and silent setups.
  - `ACTIVE` is the active and onboarded users of the setup's usage file for this month. Each row
    adds `FORECAST` and `VS <month>` (`fleet.StatsOf`).
  - `SPEND` (and each product's) is the usage file's tracked spend when its month is the report's,
    its `updated_at` is at most 2 days older than the report, and its `export_at` is at most 2 days
    older than its `updated_at` (`spend_from: usage` in `--json`). Otherwise it is the report's
    budget spend, which counts a person in two setups of one account in both, since budgets filter
    by email only.
  - It adds a `NAME` column when `organizations:ListAccounts` works, and notes setups with product
    `bedrock`, the old default of `configure`, which now requires `--product`.
  - The highest spend comes first; `--sort set-up|onboarded|forecast` orders by those counts or the
    forecast instead (setups without daily usage last; ties by account and id).
  - Uninstalled and moved setups are hidden from the table (and its `--json`) after the month they
    last reported, with a note; `--all` shows them.
- **Status**: `stale` replaces a setup's status after 25 hours without a report.
  - `daily run stopped` replaces it when the usage file's `updated_at` (or, for older files, its S3
    LastModified) is over 2 days behind the newest file or the setup's own report
    (`fleet.StoppedUsage`; in the current month a setup without a file yet is checked with its
    report's month's file).
  - `export stopped` replaces it when the file's `export_at` is over 2 days behind its
    `updated_at`, or is missing more than 2 days into the month on a modern daily run.
  - A note says since when (or that no export was written for the month), and the JSON lists them
    under `stopped`. The last charge (`as_of`) doesn't count: a setup with little use has an old
    one.
- **Other views**:
  - `--by user` lists users, one line each (account, id, email, product, kind, set up, paused,
    regions called from, budget spend and limit, forecast), of the active setups in the
    `--account` accounts only (required; `--id` and `--product` narrow it). A setup that sends
    counts only gets one line saying why (`include_emails` false, or missing: an older version).
    It refuses `--format`, which holds no emails; `--json` without `--by` still has every report's
    `people`, for scripts.
  - `--by product` and `--by day` (with `--product` and `--month`) read every setup's usage file
    for the month, including uninstalled setups', and sum them per product or per day. Days from
    the billing time on are partial (`fleet.UsageAsOf`: the newest `as_of` among files written
    within 2 days of the newest, held back to the oldest `export_at`). Active setups without a file
    are listed.
  - `--by month` reads the usage files of the last `--months` months (6 by default, up to 24,
    ending at `--month`) and sums each month's products; the current month is partial.
  - `--by region` and `--by model` sum the usage files' per-product region and model splits;
    `--by model --months N` ranks the models in each month (`fleet.RankModels`) with their move.
    `--call-region` keeps the spend called from one region (not with `--by model` or `user`: the
    files hold no region × model or per-user region split).
  - `fleet show <account>/<id>` (`fleet.Detail`) prints one setup: its reported configuration, the
    summary, daily (with running totals), product, region and model splits, and its users.
- **Filters and formats**: `--account` and `--id` (repeatable, both must match) keep only those
  setups before any view; an unknown account or id is an error listing the known ones.
  - The text tables of setups and users leave out a column a filter fixes to one value (`ACCOUNT`
    and `NAME` with one `--account`, `ID` with one `--id`, `PRODUCT` with `--by user --product`);
    csv and markdown, read without the command, keep them.
  - `--format csv|markdown` prints any view to share: plain numbers, no bars, `ACTIVE` split into
    active and onboarded, a `PARTIAL` column, no users or emails; csv is the main table only.
- **Comparisons and forecasts** (`internal/fleet/analytics.go`, shared by the CLI and the web app so
  both show the same numbers):
  - `--compare YYYY-MM` (one month) cuts the compare month to the same day when the month shown is
    the current one (`fleet.Through`, `fleet.CompareDay`; `usage.CutTo` for `bedrock-admin usage`),
    so a month so far is never set against a whole month. A past month is compared with the whole
    compare month. Active users stay whole-month counts.
  - The forecast is end of month only: the tracked spend of the complete days, scaled to the
    month's days; none before the first full day. A user's forecast scales their budget spend by
    the elapsed part of the month when the report was sent.
- **Region called from**: the cost export's `product_region_code`, else `product['region']`
  (`unknown` when neither). It is the region billed: with cross-region inference the region the call
  was sent to, not where the model ran. Only the daily Lambda reads the export, so a report sent by
  `apply` has no users' regions until the next daily run.
- The report's `region` is in the file so neither the CLI nor the Lambda needs to read the bucket's
  location across accounts.
- Readers of both tiers (and the web app's account admins) see users' emails in their scope where
  the setup sends them (`include_emails`): a group's reads are of the same objects.

### Fleet web app

`cmd/bedrock-fleet-web` serves the views of `fleet report` on the web, with AWS sign-in. The
[web app guide](fleet-web-guide.md) covers running it and its pages; this section covers how it
works.

It has four roles: global admins, group admins, account admins and Bedrock users (My usage,
`/me`). Everyone signed in can open `/profile`, which shows the STS-verified identity and each
mapping it matched (from the same `data.Explain` that decides access), so "why can't I see Z" is
answerable without logs.

**Account admins and setup admins.** A setup's admin uses `bedrock-admin usage`. For a web view of
their own setup with no extra configuration, `bedrock-admin apply` (and `move`/`uninstall`) records
its STS caller's IAM role ARN (without session name; IAM user ARNs as-is; root skipped) in the
report's optional `admin_roles` list (deduplicated, newest first, up to 5) and in the Lambda's
`REPORT_SETUP` so daily Lambda reports preserve it. `data.Explain` grants `TierSetupAdmin` for that
setup only when the caller's account matches the report's account and the exact role/user ARN
matches (never across accounts, no wildcards). For a web view of a whole account, or of one setup in
it, the central admin maps an IAM role with
`bedrock-fleet account set <account>[/<id>] --role <arn> [--name <n>]`, or sets central default
role name patterns with `bedrock-fleet account default --role <pattern>` (used by
`bedrock-fleet web login`, not `bedrock-admin web login`).

- Explicit mappings are one file per account, `_accounts/<account>.json`, in the report bucket:
  schema, account, name, the account-wide roles, a `setups` map of `<id>` → `{roles}`, and
  `updated_at`. Central default account-admin role name patterns are stored in
  `_accounts/_default.json` (`schema`, `roles`, `updated_at`) and apply only to reporting accounts
  that have no explicit `_accounts/<account>.json` entry (matching `Kind == "role"` within the
  caller's own account only). Like `_groups/`, only the bucket's account writes `_accounts/*`, so
  one writer per file keeps an update a simple read-modify-write.
- A mapping needs no access point and no AWS reader: only the app, which reads the whole bucket,
  enforces it. So it grants web access only, and the CLI has no account-admin view.
- An account admin sees their accounts' (or setups') setups and those setups' users on every report
  page, the dashboard, the setup pages, search and the attention list, but not `/groups` (403),
  `/access` or `/audit`. Another account or setup in a filter is a 400, and another setup's page a
  404 (also a sibling setup of the same account, for a per-setup admin), in HTML, JSON and CSV
  alike.
- Non-global admins get only the name of the mappings that grant them something, never other
  setups' roles. A mapping's name names the account in the app unless `BEDROCK_FLEET_ACCOUNT_NAMES`
  names it too.

- **Binary**: Go, reusing `internal/fleet` (reports, groups, scopes, and the views' sums, so the CLI
  and the app show the same numbers) and `internal/usage`; one static, distroless, non-root image.
  `bedrock-fleet-web policy` prints the app's IAM policy. Packages under `internal/fleetweb/`:
  `store`, `ingest`, `data`, `auth`, `web`, `config`. `bedrock-admin` doesn't link
  `internal/fleetweb` (a test checks it).
- **Authentication** (`auth`): AWS sign-in, the way Vault and EKS check AWS identities, so it works
  on every platform without an identity provider or load balancer feature, and people use the AWS
  identity they already have.
  - `bedrock-fleet web login`, `bedrock-admin web login`, and `bedrock web login` (`internal/weblogin`) sign an
    `sts:GetCallerIdentity` request with the caller's credentials without sending it. The signature
    covers an `X-Bedrock-Fleet-Server` header with the app's base URL and a random nonce. They POST
    it to `/api/login/aws` with an optional, unsigned `view` JSON object (`fleet`, `setup`, or
    `user`) so each CLI opens only the view matching its role without adding a signed header (which
    would break compatibility with older servers' STS header allowlist). The view can only narrow
    the caller's existing access, never expand it; older CLIs that omit `view` keep full role-based
    access. Narrowing `bedrock-admin web login` to one setup is a view filter, not a security
    boundary, when several teams share one account admin role.
  - The app accepts only official STS hosts (`sts.amazonaws.com`, or `sts.<region>.amazonaws.com`
    for a region in `BEDROCK_FLEET_STS_REGIONS`), a header equal to its base URL, a date within 5
    minutes and an unused nonce (`fleet_login_nonces`, `INSERT ... ON CONFLICT DO NOTHING`, so a
    replay on another replica fails too).
  - It replays the request to STS, which checks the signature and answers with the account, ARN and
    user ID. It returns a one-time code (60 seconds; `fleet_login_codes`, taken with
    `DELETE ... RETURNING`, so it works once across replicas), which the browser exchanges at
    `/login/aws` for the session.
  - The caller's credentials never reach the app, the request can only identify them, and the app's
    own role needs no STS rights.
  - The principal is the account, the role ARN (`arn:aws:iam::<account>:role/<name>`, from the
    assumed-role ARN, path dropped) or IAM user ARN, and the session name.
  - The session is an AES-GCM sealed cookie (`__Host-bedrock-fleet`, `HttpOnly`, `SameSite=Lax`,
    `Secure` over https; over plain http `bedrock-fleet-<port>`, since cookies ignore the port and
    two local apps would sign each other out) for `BEDROCK_FLEET_SESSION_TTL` (8h). It holds only
    the principal (including its narrowed `view`, recorded in `/audit` and shown on `/profile`), plus
    an optional `view_as_group`: a global admin's read-only preview of a group admin's view, narrowed
    through the same authorization path and cleared on sign-out and on a fresh sign-in.
  - Sign-out is a POST with a CSRF token and an Origin check. A token that doesn't match (a tab from
    an older session) lands on `GET /logout`, which asks again with the session's token.
  - Removing someone's AWS access doesn't end a session they have (accepted: sessions are short,
    and the mappings apply on each request).
  - Sign-ins, denials and sign-outs are audited with the role ARN and session name.
  - For development and tests: a local sign-in as a fixed role (`BEDROCK_FLEET_DEV_ROLE`) replaces
    AWS sign-in and refuses a non-loopback listen address. `BEDROCK_FLEET_STS_ENDPOINT` points the
    check at a fake STS, and `BEDROCK_FLEET_NOW` starts the app's and `bedrock-fleet`'s clock at a
    fixed time, for month-boundary tests (sign-in and sessions keep the real clock). Both are for
    tests only and logged as a warning.
- **Authorization** (`data.Resolve`, `Snapshot.For`): roles come from the session's role ARN,
  matched exactly or by a glob (`*`, in the role name only) by `fleet.MatchRole`.
  - A role in `BEDROCK_FLEET_GLOBAL_ROLES` makes a global admin, which covers everything. Otherwise
    the grants add up: a group's `readers` make a group admin, an account mapping's `roles` an
    account or setup admin (the role must be in that account), and a personal role
    `bedrock-user-<id>-<name>` whose account has a setup `<id>` in the fleet a Bedrock user. A
    person's account scope is the union of their account-wide and per-setup grants, and with a
    group mapping the union of both, never more.
  - A Bedrock user sees only their own row (`/me`; other pages redirect there, and the API and CSV
    answer 403).
  - Roles are resolved again on each request against the current `_groups` and `_accounts` files,
    so a change takes effect at the next sync, for people already signed in too.
  - Every view, filter, CSV and error message works on the caller's view only: the snapshot cut to
    their groups' members (`Group.Keep`) and their account grants (`fleet.ContainsSetup`), with only
    those groups. A `group` filter outside them is a 400; an unknown account lists only accounts in
    scope.
  - No access is a 403 page, showing the ARN and how to get access, and an audit `denied`.
- **Storage** (`store`): PostgreSQL (pgx), or SQLite (modernc, no cgo) for one node and
  development. Migrations are idempotent, under an advisory lock on PostgreSQL.
  - `fleet_objects` is the read model: one row per report, usage or group key with its ETag,
    version ID, time and body. An upsert changes a row only when the ETag or version differs, so
    replays and duplicate events are harmless, and each change bumps a generation counter.
  - `fleet_audit` holds sign-ins, sign-outs and denials, with the client IP (`X-Forwarded-For` only
    from `BEDROCK_FLEET_TRUSTED_PROXIES`, rightmost untrusted hop) and the raw addresses. It is
    indexed by time, and by email, event and roles with time, for the Sign-ins page's filters and
    pages (100 a page, by offset). Every replica deletes events older than
    `BEDROCK_FLEET_AUDIT_RETENTION` (a year) at start and hourly, 1000 rows a statement, so a big
    prune never holds the table; deletes from two replicas don't conflict.
  - `fleet_login_nonces` and `fleet_login_codes` hold the sign-in nonces and one-time codes until
    they expire, and every replica deletes expired rows.
  - *Schema changes are expand and contract.* A release only adds tables, columns (with defaults)
    and indexes, so old and new replicas share the database during a rolling update, a rollback
    runs the older version on the newer schema, and a database restored from an older snapshot
    upgrades on start. Dropping or renaming something takes two releases: first stop reading it,
    then, once no supported version reads it, drop it. `TestMigrateIsExpandOnly` fails on a `DROP`,
    `RENAME`, `ALTER COLUMN`, `TRUNCATE` or `DELETE FROM` in `Migrate` unless the statement is on
    its reviewed allow-list (today only the drop of `fleet_logout_hints`).
- **Ingestion** (`ingest`): `Sync` lists the bucket and fetches only keys whose ETag changed (8
  workers), deleting rows of keys gone; `Fetch` reads one key. Only report, usage and group keys
  are read (`Classify`), and a body must match its key (`Check`). The `Controller` picks the mode
  at start and re-checks it at run time:
  - *Event mode* when a queue is configured (`BEDROCK_FLEET_QUEUE_URL`), or found by the tag
    `bedrock-admin:report-events` with the bucket as value among the queues named for the bucket
    (`ListQueues` with the prefix `bedrock-events-<bucket>`, `ListQueueTags`; a queue whose tags
    can't be read is skipped, as other buckets' queues are with a least-privilege role), and
    `GetQueueAttributes` and a receive work. Consumers run on every replica: they long-poll only as
    many messages as they have free workers (8), fetch or delete only the event's key, and delete
    the message after the store changed; a failure leaves it to SQS's retry and, after 5 receives,
    the DLQ. The leader re-syncs at start and every hour, as a safety net: an event names only
    its key, so one that is lost is caught only by listing the bucket.
  - *Pull mode* otherwise: the leader re-syncs every 5 minutes (at least 30 s).
  - The leader is the replica holding a PostgreSQL session advisory lock (always the one process
    on SQLite); the others try the lock every 15 s and take over when it dies. In a rolling update
    the old replica still leads when the new one starts, so the new one syncs within 15 s of the
    old one stopping, not a whole sync interval later.
  - A queue that fails at run time (or doesn't answer the probe within 30 s) switches the app to
    pull, and the queue is tried again with exponential backoff from 30 s to 15 minutes.
  - `/healthz` and the logs show the mode, whether it's a fallback, leadership and the last sync.
- **Serving** (`data`, `web`): pages never touch S3 or wait on the database.
  - *Snapshot.* The `Loader` rebuilds an in-memory snapshot from the store when the generation
    changes (kicked by ingestion, or every 15 s for other replicas' changes). As in `fleet report`,
    a report's spend is its setup's tracked spend when the usage file of its month is fresh
    (`UseTrackedSpend`, applied when the snapshot is built). `/setups` and the dashboard's setups
    table hide uninstalled and moved setups of earlier months (`HideRemoved`; only the CLI's `--all`
    shows them, as they are a one-off change), while the sums still count them. The sums
    (forecast, compare, region, model ranking) come from `internal/fleet`, shared with the CLI.
    Months are limited to the last 24, like `--months`.
  - *Pages.* Server-rendered `html/template` pages with the same filters, sorts and columns as
    `fleet report`. Pages render into a buffer, so a template error is a clean 500. The dashboard is
    `/`, the setups table `/setups`, each setup's page `/setups/<account>/<id>` (a 404 outside the
    caller's scope), and the users view `/users` (every user in scope by default, the most spend
    first). Days and months are one page, Spend (`/spend?by=day|month`); `/days` and `/months`
    answer 301 to it with their query, so bookmarks and `format=csv` scripts keep working. The
    dashboard's breakdown cards (product, region, group and setup) show the top 10 and link to the
    full view. The access page (`/access`) and the audit log are for global admins. A separate data
    freshness page was left out: each setup's last report and stale badge, and `/healthz`, cover
    it. The [web app guide](fleet-web-guide.md#pages) describes each page.
  - *Tables, filters and CSV.* There is no download or Show button: filters apply on change through
    `app.js` (a `<noscript>` Show button is the fallback), and `format=csv` on a report page's URL
    serves its table to scripts (cells that start like a formula get a leading `'`). `/users` has no
    CSV, as it lists emails. Column headers are sort links (`sort=<column>&dir=`), sorted on the
    server with a stable sort so the table, CSV and bookmarks agree without JavaScript: any column
    sorts, numbers descending and text ascending first, missing values last; an unknown column is a
    400. Filter values (accounts, setup IDs, products, groups, months with data) are listed from the
    caller's scoped view, never the whole fleet. The dashboard's cards link to the rows behind them
    (`/users?status=...`, `/setups?reporting=stale` or sorted), in the same scope; the users and
    setups pages show the current state, so for a past month only spend links.
  - *Charts.* Apache ECharts 5.5.1 (SVG renderer), vendored into the binary with its sha256 pinned
    by a test and served only by `bedrock-fleet-web`, never a CDN, under `script-src 'self'`. Chart
    data is a JSON `<script type="application/json">` block, and every chart has a table with the
    same numbers (newest period first, unlike the chart; sortable), which is what shows without
    JavaScript.
  - *Layout.* The logo and favicon are the SUSE chameleon from suse.com (see the
    [web app guide](fleet-web-guide.md#security)), embedded in light and dark variants. The sidebar
    collapses to an icon rail (inline SVG, labels kept for screen readers), kept in `localStorage`
    like the theme and applied before the first paint by `theme.js`; below 960 px it is a top bar.
    Its **Setups**, **Groups** and **Users** badges count what the active filters show. Its
    "Updated" line is the snapshot's load time, or an amber "Not updating" when the database or the
    last bucket sync fails. Its account menu is a `details` element (no ARIA menu role; `app.js`
    keeps `aria-expanded` and closes it on Esc or an outside click). The top bar's Back and Forward
    buttons are progressive enhancement: a same-app `sessionStorage` stack (it survives reloads in
    the tab), paired with the Navigation API, so they never leave the app or return to sign-in.
  - *Search and attention.* The search dialog (an ARIA combobox and listbox, ⌘K/Ctrl+K) fetches
    `/api/search` once per page (`no-store`): the scope's installed setups, accounts, report users
    and models with spend this month or last, filtered in the browser. Needs attention counts stale
    setups and setups whose daily usage stopped (each once, as its status badge shows it), and the
    scope's paused and near-limit users, linking to `/setups?reporting=stale|stopped` and
    `/users?status=...`. The scope chip names what the person sees, never the page.
  - *Notes and help.* Views return their notes as `notices` alongside a one-line `summary` and
    per-column help. Notes use one notice component (info, warning, error; `role="status"`, or
    `alert` for errors) under the title bar and filters, with any list in a collapsed disclosure;
    a `hint` (which month is shown, and why) is a muted line. Missing and stopped daily usage is
    one warning listing each setup once. Column help is an info button's tooltip in the header
    (`aria-describedby`), so there are no footnotes under tables.
  - *IAM principals* render as compact chips (`name · user · acct`, `name · role · acct`, or
    `PermissionSet (SSO) · acct`), with the full ARN on hover and click-to-copy; for non-global
    admins, account IDs and click-to-copy ARNs are shown only for in-scope accounts (a group's
    member accounts or the viewer's own account), and omitted for out-of-scope readers.
  - *Account names.* The app has no Organizations rights, so account names, shown as
    `Production (111122223333)` and as a `NAME` CSV column, come from its settings
    (`BEDROCK_FLEET_ACCOUNT_NAMES`).
  - *Headers.* Every response sets a strict CSP (`default-src 'none'`, `script-src` and
    `style-src 'self'`, `frame-ancestors 'none'`), `X-Frame-Options: DENY`, `nosniff`,
    `Referrer-Policy: same-origin`, and HSTS over https (`web.headers`).
  - *Static files and API.* Static files are content-hashed (`?h=`, immutable caching, ETag, gzip).
    `/api/dashboard` and `/api/setups/...` return the same models as JSON, and `/api/search` the
    search index; all answer 401 when signed out.
- **Least privilege**: the app may only `s3:ListBucket` and `s3:GetObject` the bucket, and on its
  queue `sqs:ReceiveMessage`, `sqs:DeleteMessage`, `sqs:GetQueueAttributes` and
  `sqs:ListQueueTags` (with `sqs:ListQueues` on `*`, which can't be narrowed, to find it). It never
  writes to S3 or changes groups.
- **Events** (`fleet init --events`, `internal/fleetcli/fleetevents.go`): an SSE SQS queue
  `bedrock-events-<bucket>` (dots replaced, 20 s long polling, 60 s visibility) tagged
  `bedrock-admin:report-events=<bucket>`, whose policy lets only `s3.amazonaws.com` for this bucket
  and account (`aws:SourceArn`, `aws:SourceAccount`) send and denies requests without TLS; a DLQ
  `<queue>-dlq` (14 days, `maxReceiveCount` 5); and a bucket notification
  `bedrock-admin-report-events` for `s3:ObjectCreated:*` and `s3:ObjectRemoved:*` on `.json`,
  merged with the bucket's other notifications. Created DLQ first, then the queue, then the
  notification (S3 checks it may send); `--events=false` removes them in the reverse order. Without
  the flag, `fleet init` fixes an existing queue's attributes, policy and tag, and skips the
  queue when the caller has no SQS rights. S3 delivers to a new queue only minutes after the
  notification is set (3 to 5 in the e2e) and drops earlier events; the start sync and the hourly
  re-sync cover them, and the e2e waits for a probe object's event before starting the app.
- **Reactive design**: responsive (pages from memory; a concurrency limit of 256 requests answers
  503 with `Retry-After` beyond it; server timeouts), resilient (ingestion isolated from serving; a
  failing database or bucket leaves the last snapshot served with `/healthz` `degraded`; the
  database is retried with backoff at start; per-object failures are logged and retried by the next
  sync), elastic (stateless replicas, sessions in cookies, one leader for syncs, consumers on all)
  and message-driven (S3 events through SQS, back-pressure by receiving only for free workers).
- **Health**: `/readyz` is 503 until the first snapshot; `/healthz` is always 200 with `ok` or
  `degraded`, the mode and times, and no account IDs, queue URLs or error text, since it is public.
- **Image**: `ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web`, for linux/amd64 and linux/arm64, pushed by
  `.github/workflows/image.yml` on a `main` commit that changes the image (`:main`,
  `:sha-<commit>`; `paths-ignore` skips docs, tests, deployment files and the packages the image
  doesn't import, and `TestImagePathsIgnore` fails if a pattern matches a file the image is built
  from) and on every `v*` tag (`:v1.2.3`,
  `:v1.2`, `:latest`) with only `GITHUB_TOKEN` and `packages: write`, OCI labels (source, licence)
  and BuildKit's SLSA provenance and SBOM in the registry. The Dockerfile cross-compiles on the
  build platform, so neither platform builds under emulation (the cgo-free SQLite driver would take
  long there). It is the only documented registry (the guide, the chart and the stack's example),
  pinned by digest. The package is public, so ECS and Kubernetes pull it without registry
  credentials; Fargate tasks need egress to ghcr.io (a public IP or a NAT gateway: there is no VPC
  endpoint for it, unlike ECR).
- **Runs anywhere**: AWS is used only to read the bucket and its queue and, as an option, to sign in
  to RDS, with the SDK's default credentials. Short-lived credentials on every platform: the ECS
  task role, EKS Pod Identity or IRSA, the EC2 instance profile, a web identity from a projected
  service account token on other clusters (the chart's `aws.webIdentity`), IAM Roles Anywhere's
  signing helper as a loopback metadata sidecar (the image has no shell, so `credential_process`
  can't run), and a static key only as a last resort.
- **Deployment** (`deploy/`): `docker/Dockerfile`; `aws/bedrock-fleet-web-ecs.yaml`, an ECS
  service on Fargate behind an internet-facing network load balancer with Elastic IPs, with RDS
  PostgreSQL, the secrets in Secrets Manager (a generated database password rather than RDS's
  managed one, which rotates under running tasks) and the least-privilege task role (App Runner is
  closed to new customers from 2026-04-30); `helm/bedrock-fleet-web`, with probes, an Ingress, an
  IRSA-ready service account, secrets from an existing Secret, a web identity, extra volumes and
  sidecars, and an optional throwaway PostgreSQL. The ECS stack first used ECS Express Mode, but
  its URL and addresses change and can't be allow-listed, and every deploy took about ten
  minutes. Fixed IPs let IT add plain A records and firewall rules: one Elastic IP by default, a
  second zone and IP with `SecondIp=true`; each Elastic IP is its own resource with deletion
  policy `Retain` (or an existing allocation), so adding or removing a zone updates the load
  balancer's subnet mappings in place and keeps the first IP. The load balancer terminates TLS
  with an ACM certificate (TLS 1.3/1.2 policy), or forwards plain TCP on port 80 for a test
  before DNS exists, and preserves the client's IP towards IP targets, so the audit log needs no
  trusted proxy. Its security group admits `AllowedCidr` only and may reach the tasks on 8080
  only; the tasks accept only that security group, and run in public subnets with a public IP so
  that no NAT gateway is needed. Deploys are rolling (100% minimum, 200% maximum) with the
  deployment circuit breaker. `DatabaseAuth=iam` runs `db setup-iam` in a one-off Fargate task
  from a custom resource before the service starts. A database restored from a snapshot keeps its
  old master password, so a small Lambda (`MasterPasswordReset`) sets it to the stack's secret.
- **Environments** (`scripts/fleet-env.sh`, `deploy/envs/`, `make env-<phase> ENV=dev|staging|prod`):
  one script runs each environment's life cycle (setup, install, upgrade, status, uninstall,
  teardown, and an idempotent `up`). dev is a local kind cluster with the Helm chart and a
  throwaway PostgreSQL; staging and prod are the ECS stack. No data needs a backup: every report
  comes back from the bucket, which the script never changes. Only the sign-in audit log would be
  lost, so prod (`RetainOnDelete=true`) keeps one database snapshot (a pre-upgrade one, or the
  final one at teardown; the older ones are deleted once the new one is available) and a new prod
  stack restores it (`DatabaseSnapshot`, carried forward on every update since changing it
  replaces the database). Images are pinned as `tag@digest`, never `latest`. Every install and
  upgrade goes through a change set that aborts on replacing or removing a stateful resource; prod
  takes only an image staging runs healthy, and asks for the stack name. The rollout is verified
  through the ECS deployment state and the version on `/healthz`. The script uses the operator's
  own profile, so its rights are the operator's; the actions per phase are in the guide.
- **Database IAM authentication** (`BEDROCK_FLEET_DATABASE_IAM_AUTH`): on RDS or Aurora the app
  makes a 15-minute IAM token for each new connection (pgx `BeforeConnect`, signed in the
  database's region with the app's credentials), so no password is stored. `bedrock-fleet-web db
  setup-iam`, run as the admin user, creates the tables and a login role with `rds_iam`, and
  gives it the tables (on PostgreSQL 16+ the admin first takes `SET` on the role it created, since
  `CREATEROLE` no longer implies it). It can run again. The app's identity gets `rds-db:connect`
  on that one user. Password URLs stay for SQLite, local PostgreSQL and Helm.

## 9. Usage and untracked spend

`bedrock-admin usage` reads spend from two places, and no Cost Explorer:

| Data | Source |
| --- | --- |
| This month's limits and pause states | AWS Budgets |
| Spend, tracked and untracked, this month and past months | The cost export's Parquet files |
| Past limits and pause states | The snapshots |

The forecast for this month is the spend so far, scaled to the whole month.

`--by product` groups tracked spend by each user's product (the file's for this month, the
snapshot's for past months) instead of per user, so it works before `product` is a cost allocation
tag. Untracked spend has no product and stays per caller. `ACTIVE` counts users who spent at least
$0.01 in the month. `--product` (repeatable) keeps only those products' users with any `--by`, and
leaves out untracked spend, which has no product.
`--by day` adds up the export's hourly lines by `line_item_usage_start_date` (UTC): per day, the users
who spent at least $0.01 that day, tracked and untracked spend, and a text bar. Days from the newest
line's day on are marked partial.

The CLI lists `s3://<bucket>/<prefix>/<export>/data/BILLING_PERIOD=YYYY-MM/*.parquet`, streams each
file, reads only the columns below, and adds up the cost per caller. No query engine is needed.
The export holds every service's lines, so in most accounts only a few rows have a caller. Per row
group it reads the caller column first, then the other columns a page at a time (parquet-go holds
one page and the column's dictionary, never a whole column), keeping only the values of the rows
with a caller and, of the `tags` and `product` maps, only the entries it looks up; repeated ARNs,
models and regions are kept once. Memory follows the model calls, not the file:

| Export file (one row group) | Peak RSS |
| --- | --- |
| A real one: 901,416 rows, 996 calls | 21 MB (1.37 GB up to 1.6.0) |
| 9,000,000 rows, 1,000 calls | 33 MB |
| 900,000 rows, 100,000 calls | 85 MB |
| 9,000,000 rows, 100,000 calls | 93 MB |

Up to 1.6.0, the reader kept every value of the group, and the daily-run Lambda ran out of its
1 GB on the first file above. Each daily run logs, per month, the rows scanned and the lines kept,
then the run's peak memory, so a trend towards the limit shows in CloudWatch before a run fails.

| Column | Use |
| --- | --- |
| `line_item_iam_principal` | The caller ARN; rows without one are not model calls |
| `tags` | `iamPrincipal/owner`; a row without a known owner is untracked |
| `line_item_unblended_cost` | Cost |
| `line_item_usage_start_date` | Last used |

Untracked spend is spend that no budget counted. Each caller is classified by its ARN:

| Used via | Caller |
| --- | --- |
| `SSO role <permission set>` | An SSO session called Bedrock directly, outside the personal role |
| `personal role without owner tag: <role>` | A personal role whose calls had no owner tag, for example before Step 1.6 was active |
| `personal role without budget: <role>` | A personal role tagged with an owner who has no budget in the file |
| `role <role>` | Any other IAM role |
| `IAM user` | An IAM user, including long-term Bedrock API keys |

The "who" is the last part of the ARN: the SSO email for SSO sessions and personal roles. So
untracked spend is still attributed to a person, after the fact. The cost export lags up to about
16 hours.

## 10. The `id`: several setups in one account

Each `bedrock.yaml` is one setup, named by its `id`. Every account-level name ends in the id, and
everything `apply` creates is tagged `bedrock-admin:id` with it (EventBridge schedules can't be
tagged, so for the schedule the id is in its description). Several setups can therefore share one
AWS account, each with its own users, limits, models, pause policy, monthly Lambda, cost export and
bucket. One account with a single setup is the same thing with one id.

Several teams can also share one setup: a user's own `product:` overrides the file's `product` tag on
their role, so spend splits by team in billing while one admin keeps one file. A setup per team is
for teams with their own admins, models or settings.

| Resource | Name |
| --- | --- |
| Personal role | `bedrock-user-<id>-<name>` under `/bedrock-users/<id>/` (≤ 64 characters: id ≤ 20, name ≤ 30) |
| Budget | `bedrock-<id>-<name>` |
| Pause policy | `bedrock-deny-<id>` |
| Pause SNS topic | `bedrock-pause-<id>` |
| Monthly Lambda, its role, its schedule | `bedrock-monthly-unpause-<id>` |
| Daily schedule | `bedrock-daily-<id>` |
| Scheduler role | `bedrock-monthly-unpause-scheduler-<id>` |
| IAM user policy | `bedrock-iam-users-<id>` |
| Web search gateway, its role | `bedrock-web-search-<id>`, `bedrock-web-search-gateway-<id>` |
| Cost export, bucket | `bedrock-cur-<id>`, `bedrock-cur-<account>-<id>` |

`apply`, offboarding, `uninstall` and the monthly Lambda only change resources of their own id:

| Found | Result |
| --- | --- |
| A setup resource tagged with the same id | Managed: created, updated or removed as the file says |
| A setup resource with the same name but another id's tag, or none | Conflict: remove it, then apply |
| A personal role under `/bedrock-users/<id>/` without the tag | `not managed`, left alone |
| Another id's resources | Not looked at (except by `usage`, below) |

- One person can be a user of several setups, with a role and a budget in each. `bedrock setup
  --id <id>` picks the role and is required unless `--role-arn` is given; `apply` always prints it.
- Each setup's cost export covers the whole account. `usage` counts spend through other ids'
  personal roles as neither tracked nor untracked and prints it as one line, "Other setups in this
  account".
- `export` without `--id` takes the id of the only `bedrock-deny-<id>` policy, and asks for `--id`
  when there are several.
- `setups` lists every id in the profile's account (one per `bedrock-deny-<id>` policy) with its
  users, paused count, latest personal-role use, spend and budget. A setup is idle when no personal
  role has been used for 30 days and the policy is older than that; `plan` adds a best-effort note
  for other idle ids. An id can't be renamed: apply the new id, users rerun `bedrock setup --id`,
  then `move --from <old>` (run with the new id's file) offboards the old id's users and uninstalls
  it, as `users: []`, `apply --yes` and `uninstall` with the old file would. It rebuilds the old
  setup's cost export and report settings the way `export` does, refuses until every user in the
  file has a role with the new id, names the old users missing from the file, and refuses
  `--delete-data` when both ids share the cost export bucket. Its report has status `moved` and
  `moved_to`, so `fleet report` shows the old setup as moved and leaves it out of the totals.
- AWS allows five cost exports per account. When a setup without `shared_with` has no export yet
  and the account already has five, `plan` makes its cost export item a conflict (so `apply`
  creates nothing) that names the live setups with an export, those whose bucket is in the setup's
  region first, the first as the `shared_with` to set. It reads the exports' tags and destinations
  only when the count is at the limit. A new setup with `cost_export.shared_with: <owner>`
  reads the owner's export and bucket (their names default to the owner's) instead of making its
  own:
  - `plan`/`apply` never create or change them while the tagged owner still exists. They show
    `shared with <tag id>`, and a conflict when they're missing, untagged or write elsewhere than
    `cost_export` says. As its first mutating step (before creating the Lambda), a sharing `apply`
    writes a small JSON marker at `bedrock-admin/readers/<id>` (`{id, shared_with, at}`) in the
    shared bucket; the reader's `uninstall` removes it. When the tagged owner no longer exists in
    `SetupIDs` (an orphaned export or bucket), `plan` offers an `Update` item that retags it to
    this reader through the normal `plan`/`apply` flow (concurrent orphan claims are last-tag-wins
    and the next `plan` shows the resulting owner). After a handover or claim, the new owner's
    `plan` shows `owned (handed over from <old>)` (even while its file still has `shared_with`)
    and its `plan`/`apply`/`uninstall` and fleet report behave as an owner.
  - Sharing is for new setups only: an id that already has `bedrock-cur-<id>`, or whose Lambda
    reads another bucket, is a conflict; it moves to a new id that shares instead.
  - The setups that read a bucket (`BucketUsers`) are the other live setups in `SetupIDs` that have
    a reader marker at `bedrock-admin/readers/<id>` (covering custom `snapshot_prefix` values and
    the window before the Lambda is created), whose Lambda has the bucket in `SNAPSHOT_BUCKET`, or
    that have files in the bucket under `bedrock-admin/snapshots-<id>/` or
    `bedrock-admin/usage/<id>/` (owner prefixes/markers and ids no longer in `SetupIDs` are
    ignored). `bedrock-admin setups` shows them (`read by …`), and the owner's setup page in the
    fleet web app shows them from `export_readers` and same-account `shared_with` reports. While
    there are any readers, the owner can't rename the export or change its destination (a conflict
    naming them).
  - `uninstall` and `move` of the tag holder keep the export and bucket and retag both
    `bedrock-admin:id=<first remaining reader>`, export first; `--delete-data` keeps the bucket.
    Just before deleting or handing over either resource, `uninstall` and `move` recompute the
    readers and verify the handover target still exists; if the list differs from the plan, that
    item aborts ("readers changed since plan; re-run") without deleting anything. A sharer's
    `uninstall` removes its reader marker, keeps the export and bucket, and with `--delete-data`
    deletes only its snapshot and usage prefixes.
  - Usage files are already per id (`bedrock-admin/usage/<id>/`), and the Lambda's permissions are
    scoped to the id's prefixes, so sharers can't read or overwrite each other's files.
  - A reader may be in another region than the owner's bucket: CUR 2.0 covers the whole account.
    Only an owner gets the "bucket in another region" conflict. A reader's checks use the bucket's
    real region (its export destination, the reader marker), and its Lambda gets
    `SNAPSHOT_REGION=<bucket region>`, set only when that differs from the Lambda's, to read and
    write the bucket with a client in that region. The Lambda role's S3 ARNs carry no region.
  - Each Lambda's `BEDROCK_ADMIN_VERSION` holds the bedrock-admin version of the last `apply`
    (falling back to `REPORT_SETUP`'s `version`). Releases before it rewrite the whole environment
    and drop it. A reader's `plan` reads the owner's Lambda and warns on its cost export item when
    that version is before v2.0.0, which deletes a shared export on `uninstall` or `move`, or when
    it can't tell. Recording the version updates every Lambda on the first `apply` after an upgrade
    (`record bedrock-admin <version>`), as `REPORT_SETUP` already did for setups with a report.
- Shared by every setup in the account (org level): the `iamPrincipal/owner` cost allocation tag
  (Step 1.6) and the block on direct model calls, and Identity Center itself.

There is no adoption of untagged resources. `bedrock-admin export` captures an existing setup's users
into a file, as a convenience.

## 11. Security model

| Who | Can use a personal role? |
| --- | --- |
| The user, signed in with SSO, session name = their email | Yes, their own role only |
| Another user, with any session name | No |
| An account admin (for example `AWSAdministratorAccess`) | No: the trust conditions apply to every caller |
| The IAM user named in the user's `iam_user:` | Yes, that user's role only (see [IAM users](#iam-users)) |
| Other IAM users, other roles, or a personal role chaining into another | No |

The protection doesn't depend on admin rights, because `aws:userid` is a value Identity Center
sets.

| Control | Covers | Doesn't cover |
| --- | --- | --- |
| Trust policy | Who can use a personal role | Admins who edit trust policies or tags |
| `bedrock-invoke` policy | Personal roles: allowed models only (Claude, OpenAI, baseline partner versions), Fable denied, plus the account's default project | Calls from other roles |
| Budget and pause | Spend through personal roles | Calls outside personal roles |
| `block` deny | Model calls from SSO roles except the admin set | IAM users, other roles, API keys, the admin set |
| Web search gateway role | The gateway may call only the Web Search tool | Who may call the gateway: that is the personal roles' `InvokeGateway` right on their setup's gateway |
| `usage` untracked section | Every Bedrock caller in the cost export, after the fact | Nothing in real time |

- `bedrock-admin` needs only account-level admin rights. It never changes AWS Organizations;
  `fleet init` only reads the caller's organization ID, and `fleet` lists the caller's own buckets
  and their tags to find the report bucket.
- `bedrock-admin` refuses a user's credentials: a personal role (assumed-role ARN
  `bedrock-user-<id>-<name>`) or an IAM user that is an `iam_user` in the file or tagged
  `bedrock-admin:id`. It reads the IAM user's tags with `iam:ListUserTags`; if that is denied, the
  credentials can't run `bedrock-admin` anyway. This is a guardrail against the wrong profile. IAM
  is the control: personal roles and users' IAM users have no admin rights.
- Central reports leave the account only when `report:` is set and go only to that bucket. They hold
  the users' emails unless `include_emails: false`, the setup owner's opt-out; `apply`,
  `uninstall` and `move` say which they sent and how to opt out. Who may read them: the bucket's
  account, and the readers of the groups the setup is in (through the group's access point,
  read-only). The setup's own account may only write its prefix. The web app's account admins see
  their setups through the app only. Group readers need no access to the setups' accounts and get
  none; a group's access point is created and changed only by the bucket's account.
- `bedrock-deny-<id>` and the Lambda role's pause permissions are scoped to the id's `/bedrock-users/<id>/` roles
  and the IAM users tagged `bedrock-admin:id=<id>`, and the pause SNS topic accepts publishes only
  from `budgets.amazonaws.com` for `bedrock-<id>-*` budgets in the account.
- The cost export bucket is private and writable only by Data Exports.
- `bedrock.yaml` has no secrets.
- Personal roles can call only Bedrock. An agent such as Claude Code running with the personal role
  can't do anything else in AWS.

## 12. Behavior and limits

| Topic | Behavior |
| --- | --- |
| Billing delay | Budgets and the cost export run 3 to 16 hours behind usage |
| Pause delay | A soft limit: the pause comes 3 to 16 hours after spend crosses the trigger, so users can go somewhat over |
| Pause effect | Within seconds, including running sessions. Access returns within about a minute of an unpause. |
| Re-arming | A reversed action never fires again until it is reset. `apply` and the Lambda always do both. |
| Untracked spend | No budget, no alert, no pause, no team charge. Found after the fact by `usage`. |
| Credentials | Role chaining limits personal-role credentials to 1 hour. The AWS CLI, the SDKs and Claude Code refresh them while the source profile's sign-in is valid: the Identity Center session (8 hours by default, set by the Organizations admin), or, for an IAM user access key, indefinitely. |
| Personal role scope | Bedrock only; other AWS commands need the SSO profile |
| Emails | Only AWS Budgets sends email (alerts and the automatic pause), with fixed wording. No email for a pause or unpause by hand. |
| Claude Code settings | The `/login` wizard writes `~/.claude/settings.json`, which every Claude Code session on the machine reads. Users with a personal Claude account should use a separate `CLAUDE_CONFIG_DIR`. |

## 13. Testing

Go unit tests cover the logic that doesn't need AWS: config validation, flags, the plan diff, the
Parquet reader (against the fixtures in `tests/fixtures/`), the caller classification and the
output formats. They run with `go test ./...`, and CI runs them with `go vet` and `golangci-lint` on
every pull request.

The Robot Framework suites in `tests/e2e/` cover only end-to-end behavior, with the real binaries
and a real AWS account (except `cli` and `web`):

| Suite | Covers |
| --- | --- |
| `cli` | A smoke test of the built binaries, with no AWS: they run, `configure` then `plan` stops at the AWS call, and setup IDs with `-`/`_` separators are accepted |
| `account` | The account steps: `plan`, `apply`, re-runs, `doctor` (including the four read-only central-report checks), `models`, drift fixed by `apply`, `export`, a second setup in the same account, `move` to replace one, a setup sharing another's cost export (and the handover when the owner is uninstalled; with `OTHER_REGION`, a sharer in another region), with `DATA_RETENTION_REGION` the data retention conflict, kept by `apply` until set to `none` by hand (the old mode put back), `uninstall`. Central reports: `fleet init` (and finding the bucket by its tag), the reports (listing the users and `admin_roles` by default) and usage from `apply`, the Lambda and `uninstall`, `fleet report` with `--by product`, `--by month` and `--by group`, `fleet show`, fleet groups (`group add` creates the access point, a reader reads only the group, `group remove` deletes it). The web app against the real bucket: `fleet init --events` makes the queue, `bedrock-fleet-web` finds it and takes a new report from its event, falls back to pull when `--events=false` removes it, and `bedrock-admin web login` signs in via AWS STS using `admin_roles` to open the setup-only view. `setups` with and without a file; `block policy` and `block status` with several exempt admin permission sets, and `block policy` refusing when none of them has an SSO role (read-only; `block apply` needs Organizations rights) |
| `users` | Onboarding, limit changes and offboarding, pause and unpause by hand, `bedrock-admin users` |
| `user-access` | The user flow: `bedrock setup` (a wrong id writes nothing; a rerun reuses the id), calls through the personal role (baseline models without listing them, only listed models otherwise, the other providers' `us.` profiles in a US region), a streamed Responses API call with an OpenAI model in a US region, `bedrock doctor` (also renewing an expired SSO token from the cache `bedrock login` writes), `bedrock usage` (with its daily usage file, and without one), `bedrock models`, direct SSO calls denied, a pause seen by the user |
| `iam-user` | A user with an IAM user's access key: `apply` tags the IAM user `owner`, attaches Step 1.9 and admits it in the role's trust policy, its onboarding line starts with `bedrock configure access-key`, `bedrock setup --source-profile`, calls through the personal role, direct key calls denied (even with the key's own Bedrock Allow), a pause denies the key and the personal role, removing `iam_user:` releases the IAM user |
| `usage` | The report, against Parquet fixtures uploaded to the bucket; the Lambda's daily usage files, read only by their own role (a missing one is "not found" to it), deleted at offboarding |
| `web-search` | Opt-in: turning `web_search` on creates the setup's gateway and gives a personal role the rights, the role can search, the pause denies it, the user CLI finds the gateway (also from another region) and its printed MCP server runs through the proxy, and turning it off removes the rights, the gateway and its role |
| `web` | No AWS: the web app in headless Chromium against a seeded fake S3 (moto) and SQLite. Each page as a global, group, account and per-setup admin, with no console or CSP errors: the scopes (what each sees, 400s and 404s outside them, view-as preview), the dashboard, Spend, setup, users, regions and models pages, month picking and compare (a month's total equal to its days and to `bedrock-fleet report --by month`), filters in the URL and applied on change, sorting, `format=csv`, hidden removed setups, stopped daily runs, search, Needs attention, notices and column help, theme, logo, sidebar rail and counts, and WCAG AA contrast in both themes. AWS sign-in through `bedrock-fleet web login --no-browser` against a fake STS: each role's access, the one-time link, an unknown key refused, My usage and Your profile, sign-out. `./run.sh web-preview` serves the same data to click through |
| `billing` | Real spend, the automatic pause and the monthly Lambda, in phases over a day or more; the cost export's called-from region for cross-region inference |

`scripts/fleet-env_test.sh` (`make env-test`) tests the environment script against fake `aws`,
`crane` and `curl`: the call order of each phase, the preflight, promotion, snapshot rotation,
purge and dry runs, and that the report bucket is never changed. The dev phases were also run for
real on kind (setup, install, upgrade, a re-run of `up`, uninstall, teardown).

The e2e suites are run by hand with `tests/e2e/run.sh`, not in CI. Each run applies its own setup
(`id: e2e<run id>`) and uninstalls it at the end, so it can't touch real setups or users in the same
account. See [tests/e2e/README.md](tests/e2e/README.md).

Differences from the original design spec:

- The `cli` suite doesn't test each validation rule. Validation moved to the unit tests.
- `billing.robot` needs only the admin profile. Test users spend through their own personal role:
  a test-only trust statement lets the admin profile assume it with the session name `<email>`.
- In billing phase 2 the monthly Lambda re-arms both user a (paused) and user d (off), so phase 3
  expects a and d paused again. The check that "off stays off despite more spend" is not part of
  phase 3, since the mid-month Lambda run re-arms d.

## 14. Implementation and release

- Go, one module, standard layout: `cmd/bedrock-admin`, `cmd/bedrock`, `cmd/bedrock-fleet`,
  `cmd/bedrock-fleet-web` (the fleet web app), `cmd/monthly-unpause` and `internal/`. One static binary per CLI, nothing else to
  install.
- Libraries: the AWS SDK for Go v2, `parquet-go` for the cost export, `go.yaml.in/yaml/v3`, `cobra`,
  and `text/tabwriter` for tables; for `bedrock-fleet-web`, `pgx` and the cgo-free
  `modernc.org/sqlite`.
- CI (`.github/workflows/ci.yml`): `go generate`, `go vet`, `golangci-lint`, `go test -race` on amd64
  and arm64 Linux runners, a build of the CLIs and `bedrock-fleet-web` for every release target, and a `deploy` job (the
  image's build, `helm lint` and `cfn-lint`). Its `ci` job sums up
  the others, so branch protection on `main` requires only `ci` and `commits` (`commits.yml`:
  Conventional Commit subjects and sign-offs), and PRs merge by squash. `triage.yml` keeps one
  comment on a PR listing its failed checks.
- Dependabot (`.github/dependabot.yml`): security updates only (Go modules, Actions, the e2e image);
  `.github/workflows/dependabot-merge.yml` squash-merges patch updates after CI passes; minor and
  major ones stay open for review.
- Image (`.github/workflows/image.yml`): publishes the web app's image to GHCR on `v*` tags, and on
  `main` commits that change the image (see the fleet web app's Image).
- Release (`.github/workflows/release.yml`): on a `v*` tag, GoReleaser builds the three CLIs (macOS, Linux and Windows)
  and `bedrock-fleet-web` (macOS and Linux), amd64 and arm64, with the Lambda embedded in `bedrock-admin`, and attaches
  them and checksums to the GitHub release. `install.sh` (sh and curl only) installs any of the CLIs from a
  release, checking `checksums.txt`.

## 15. Later and open items

| Item | Notes |
| --- | --- |
| SES email | For what AWS Budgets can't send: pause and unpause by hand, an unpause by `apply`, a monthly spend report. Needs a verified sender domain and SES production access. |
| Data freshness in `bedrock-admin usage` | Show how recent the cost export data is in the untracked section (`bedrock usage` does, see [section 8](#8-the-monthly-lambda-snapshots-and-central-reports)) |
| IAM account access manager | Assigns the personal role directly, without role chaining. IT must enable it in the management account; only the trust policy and the user sign-in change. |
| Exception approvals | Decide who may approve an unpause or a limit raise mid-month, and how |
| Fleet web app, later | Write actions (group changes) in the app |
