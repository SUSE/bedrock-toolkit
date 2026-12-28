# Amazon Bedrock: admin guide

For the admin of an AWS account where people use models through Bedrock. You set up the account
and manage users with `bedrock-admin`, from one file, `bedrock.yaml`.

## Contents

- [Quick start](#quick-start)
- [How it works, in short](#how-it-works-in-short)
- [Commands](#commands)
- [1. Install and check your environment](#1-install-and-check-your-environment)
- [2. Create `bedrock.yaml`](#2-create-bedrockyaml)
- [3. Set up the account: `plan`, then `apply`](#3-set-up-the-account-plan-then-apply)
- [4. Day-to-day changes are file edits](#4-day-to-day-changes-are-file-edits)
- [5. Someone got paused](#5-someone-got-paused)
- [6. Pause someone yourself](#6-pause-someone-yourself)
- [7. Read spend](#7-read-spend)
- [8. Check production](#8-check-production)
- [9. Block direct model calls](#9-block-direct-model-calls)
- [10. Turn on web search (optional)](#10-turn-on-web-search-optional)
- [11. Remove everything](#11-remove-everything)
- [The `id`: several setups in one account](#the-id-several-setups-in-one-account)
- [Several accounts](#several-accounts)
- [Central reporting (optional)](#central-reporting-optional)
- [Emails](#emails)
- [Things to know](#things-to-know)
- [Run the tests](#run-the-tests)
- [Cheat sheet](#cheat-sheet)

Each step starts with the commands to run. Click the folded sections for sample output and details.

## Quick start

First-time setup of an account:

```bash
bedrock-admin configure sso --start-url https://example.awsapps.com/start --sso-region us-east-1
#   creates your bedrock-admin SSO profile and signs you in (step 1)
bedrock-admin configure --profile bedrock-admin   # write bedrock.yaml (step 2)
#   ...add your users under users: in bedrock.yaml
bedrock-admin doctor                              # check credentials and permissions (step 1)
bedrock-admin plan                                # see what apply will create (step 3)
bedrock-admin apply                               # create it; prints the command for each new user
```

Then send each new user the commands that `apply` prints. To stop users calling
models outside their personal role, send your org admin the file `bedrock-admin block policy`
writes ([step 9](#9-block-direct-model-calls)).

After that:

```bash
# add, remove or change users: edit bedrock.yaml, then
bedrock-admin plan
bedrock-admin apply                               # --yes when it removes users
bedrock-admin usage                               # spend per user, and spend outside personal roles
```

## How it works, in short

- Each user gets a personal IAM role, `bedrock-user-<id>-<name>`, that can only call allowed models: the
  ones in `models:` plus the baseline models, or, when `models:` is empty, any Claude model except
  Fable, any OpenAI model, and the baseline models.
  They reach it from their SSO login.
- The role is tagged with their SSO email. AWS bills each Bedrock call with that tag.
- Each user has a monthly budget on that tag. At `alert_at_percent` they get an email. At
  `pause_at_percent` AWS Budgets pauses only them, by attaching the `bedrock-deny-<id>` policy to
  their role.
- On the 1st of each month, a Lambda saves a snapshot of everyone's limit and pause state, then
  re-arms every pause. Daily at 07:00 UTC it writes each user's spend per day and model from the cost
  export, so `bedrock usage` can show it.
- `bedrock.yaml` says who has access and how much they may spend. `bedrock-admin plan` shows what
  differs between the file and the account. `bedrock-admin apply` makes the account match.
- `pause` and `unpause` are commands, not file settings. Applying the file never undoes them.

## Commands

| Command | What it does | Section |
| --- | --- | --- |
| `bedrock-admin login` | Signs in again to your SSO profile in the browser, like `aws sso login` | [1](#check) |
| `bedrock-admin whoami` | Shows your admin profile's account and identity, and warns when it is not bedrock.yaml's account | [1](#check) |
| `bedrock-admin configure sso` | Creates your SSO profile in `~/.aws/config` and signs you in, like `aws configure sso` | [1](#check) |
| `bedrock-admin configure` | Writes the settings part of `bedrock.yaml`, by asking or from flags | [2](#2-create-bedrockyaml) |
| `bedrock-admin doctor` | Checks your credentials, permissions, account setup, cost export data and models | [1](#1-install-and-check-your-environment), [8](#8-check-production) |
| `bedrock-admin models` | Lists the region's inference profiles, the IDs `models:` takes. `--filter` narrows the list, `--allowed` keeps what users may call; REGIONS shows where each allowed model sends requests | [2](#choosing-models) |
| `bedrock-admin plan` | Shows what `apply` would change. Read-only; exits 2 when there are changes | [3](#3-set-up-the-account-plan-then-apply) |
| `bedrock-admin apply` | Makes the account and the users match the file. Removals need `--yes` | [3](#3-set-up-the-account-plan-then-apply), [4](#4-day-to-day-changes-are-file-edits) |
| `bedrock-admin export` | Prints the current account, including its users, as a `bedrock.yaml` | [2](#2-create-bedrockyaml) |
| `bedrock-admin pause` | Pauses a user by hand, until `unpause`. The monthly Lambda leaves it in place | [6](#6-pause-someone-yourself) |
| `bedrock-admin unpause` | Restores a paused user's access | [5](#5-someone-got-paused) |
| `bedrock-admin usage` | Spend per user (or per product or day with `--by`), and spend outside personal roles. Exits 2 on untracked spend | [7](#7-read-spend) |
| `bedrock-admin users` | Who is onboarded, who has run `bedrock setup`, and who is paused; `--commands` prints the commands to send each user | [7](#who-has-set-up) |
| `bedrock-admin setups` | Every setup (id) in the account, with users, last use and spend; flags idle ones | [id](#list-change-or-remove-a-setup) |
| `bedrock-admin uninstall` | Removes the account setup. Refuses while users remain | [11](#11-remove-everything) |
| `bedrock-admin move` | Replaces another setup in the account with this one: offboards its users and uninstalls it | [List, change or remove a setup](#list-change-or-remove-a-setup) |
| `bedrock-admin block` | Blocks model calls outside personal roles: `policy` writes the file for your org admin, `status` checks, `apply` is for the org admin | [9](#9-block-direct-model-calls) |
| `bedrock-admin web` | `web login` signs in to the fleet web app with your AWS identity and opens it in the browser | [Reporting to a central bucket](#reporting-to-a-central-bucket) |

Common flags: `-f` (config file), `--profile`, `--json`, `--quiet`, `--dry-run` and `--yes`. Exit
codes: 0 ok, 1 error, 2 ran fine but found a problem. Run `bedrock-admin <command> --help` for
details.

## 1. Install and check your environment

### Install

```bash
curl -fsSL https://raw.githubusercontent.com/SUSE/bedrock-toolkit/main/install.sh | sh -s -- bedrock-admin
bedrock-admin --version
```

Other versions, release files and building from source: [README](README.md#install). Use a
release binary: a `go install` build has no monthly Lambda inside.

### Check

You need an SSO profile for your admin permission set. Without one, create it with
`bedrock-admin configure sso`:

```bash
bedrock-admin configure sso --start-url https://example.awsapps.com/start --sso-region us-east-1
bedrock-admin whoami --profile bedrock-admin
bedrock-admin doctor
```

- `configure sso` signs you in, asks which account and permission set to use (`--account` and
  `--role` skip the question) and writes the profile `bedrock-admin` (or `--profile-name <name>`)
  to `~/.aws/config`, as in the [user guide's example](user-guide.md#step-1-create-your-sign-in-profile).
  Without `--start-url` and `--sso-region` it asks for them: both are on the Settings page of IAM
  Identity Center. A profile with the same sign-in is reused.
- `bedrock-admin login` signs in again when the session expires, so you don't need the AWS CLI.
  Without `--profile` it uses the `profile:` in `bedrock.yaml`, else the only SSO sign-in in
  `~/.aws/config` (profiles that share one `sso-session` count as one).
- `whoami` shows the account and permission set the profile signs in as.
- `bedrock-admin` is only a suggested profile name: any profile for the admin permission set works.
- `doctor` prints `ok` or `FAIL` per check, with the fix under each failure, and exits 2 when one
  failed. Before you have a `bedrock.yaml` it stops at the first check and tells you to run
  `bedrock-admin configure` (step 2).

<details>
<summary>What doctor checks</summary>

| Check | Passes when |
| --- | --- |
| `config` | The file loads and is valid |
| `credentials` | The profile has valid credentials. Fix: `bedrock-admin login --profile <profile>` |
| `permissions` | It could read every part of the account setup |
| `Step 1.1` to `Step 1.9` | Each account setup item is in place (one line per item, as in `plan`) |
| `cost export data` | The export has delivered files, and the newest is less than 48 hours old |
| `central report` | When `report:` is not set: `ok` noting central reporting is off (and when `cost_export.shared_with` is set, that sharing a cost export doesn't share its central report), with the `configure` and `apply` commands to enable it |
| `central report config` | When `report:` is set: `report.bucket` and `report.region` are configured |
| `central report lambda` | When `report:` is set: the daily Lambda's `REPORT_SETUP` matches `report.bucket` / `report.region` and the `bedrock-daily-<id>` schedule is enabled and targets it (read-only; warns if `lambda:GetFunction` or `scheduler:GetSchedule` is denied) |
| `central report role` | When `report:` is set: the Lambda role's inline policy allows `s3:PutObject` on `arn:aws:s3:::<bucket>/<account>/*` (read-only; warns if `iam:GetRolePolicy` is denied) |
| `central report upload` | When `report:` is set: CloudWatch Logs for `/aws/lambda/bedrock-monthly-unpause-<id>` show a recent successful upload with no newer error (`AccessDenied`, `NoSuchBucket`, wrong region). Warns if no daily run has happened yet or `logs:FilterLogEvents` is denied |
| `direct model calls` | Every permission set but the admin one carries the deny ([step 9](#9-block-direct-model-calls)). A warning otherwise |
| `model <id>` | A test call to every model of the setup works: each in `models:` and each baseline model Step 1.5 enables (only the baseline when `models:` is empty), each from a region that offers it (`(in us-east-1)` for another geography's profile) |

Outside the management account, Step 1.6 can only be inferred (see the
[step table](#3-set-up-the-account-plan-then-apply)). Its `WARN` doesn't change the exit code, but
take it seriously: until the tag is active, budgets count no spend, so nobody gets alerts or is
paused.

</details>

<details>
<summary>Sample output</summary>

```text
$ bedrock-admin doctor
ok    config: bedrock.yaml (id acmeprod, 4 users)
ok    credentials: arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_BedrockAdmin_0a1b2c/admin@example.com (account 111122223333)
ok    permissions: read every part of the account setup
ok    Step 1.1 cost export bucket bedrock-cur-111122223333-acmeprod: ok
ok    Step 1.1 cost export bedrock-cur-acmeprod: ok
ok    Step 1.2 pause policy bedrock-deny-acmeprod: ok
ok    Step 1.3 pause SNS topic bedrock-pause-acmeprod: ok
ok    Step 1.4 Lambda role bedrock-monthly-unpause-acmeprod: ok
ok    Step 1.4 scheduler role bedrock-monthly-unpause-scheduler-acmeprod: ok
ok    Step 1.4 Lambda bedrock-monthly-unpause-acmeprod: ok
ok    Step 1.4 schedule bedrock-monthly-unpause-acmeprod: ok
ok    Step 1.4 schedule bedrock-daily-acmeprod: ok
ok    Step 1.5 data retention: none in 17 regions
ok    Step 1.5 model us.anthropic.claude-opus-5-5: ok
ok    Step 1.5 model us.anthropic.claude-sonnet-5-5: ok
ok    Step 1.5 model us.anthropic.claude-haiku-5-5: ok
WARN  Step 1.6 cost allocation tag iamPrincipal/owner: can't check from this account (only the management account can); budgets count spend only once it's active
      fix: ask your org admin to activate iamPrincipal/owner in the management account (Billing → Cost allocation tags)
WARN  direct model calls: permission sets without the deny (unless an SCP blocks them): AWSAdministratorAccess, AWSPowerUserAccess
      fix: see bedrock-admin block status
ok    cost export data: 12 files, newest 2026-10-08 11:08 UTC (5h0m0s ago)
ok    model us.anthropic.claude-opus-5-5: test call ok
ok    model us.anthropic.claude-sonnet-5-5: test call ok
ok    model us.anthropic.claude-haiku-5-5: test call ok
```

</details>

### Admin permissions

A permission set with `AdministratorAccess` has everything you need; you don't need AWS
Organizations rights. [`block`](#9-block-direct-model-calls) leaves out `BedrockAdmin` and
`AWSAdministratorAccess` by default (or pass your admin permission set names with repeatable
`--admin-permission-set`): the block denies model calls from every other SSO role, and `apply` and
`doctor` make model calls. `AWSAdministratorAccess` is exempt by default because an account
administrator can create IAM roles anyway; `AWSPowerUserAccess` stays blocked.

<details>
<summary>Rights per service</summary>

| Service | Used for |
| --- | --- |
| IAM | Roles and policies under the paths `/bedrock/` and `/bedrock-users/`, their tags and inline policies, `iam:PassRole` for the Lambda and scheduler roles, and reading the inline policy of the `AWSReservedSSO_*` roles (`block status`, `doctor`). With `iam_user:` users: `iam:GetUser`, `iam:ListUserTags`, `iam:TagUser`, `iam:UntagUser`, `iam:AttachUserPolicy`, `iam:DetachUserPolicy`, `iam:ListAttachedUserPolicies` and `iam:ListEntitiesForPolicy` (Step 1.9) |
| AWS Budgets | Budgets and notifications (plus deleting legacy budget actions when migrating an older setup) |
| SNS | The pause topic `bedrock-pause-<id>`, its topic policy, tags and Lambda subscription (Steps 1.3 and 1.4) |
| Data Exports (`bcm-data-exports`) | The CUR 2.0 export (Step 1.1) |
| S3 | Creating the cost export bucket, its policy and public access block; listing and reading the export and snapshot files. Include `s3:GetBucketLocation` on the bucket: `usage` and `doctor` read the bucket's region with it. |
| Lambda | The monthly/pause Lambda (Step 1.4), including `lambda:AddPermission` / `lambda:RemovePermission` / `lambda:GetPolicy` for SNS invocation |
| CloudWatch Logs | Optional: `logs:DescribeLogStreams` and `logs:FilterLogEvents` on `/aws/lambda/bedrock-monthly-unpause-<id>` so `doctor` can verify recent central-report uploads (skipped with a warning when missing) |
| EventBridge Scheduler | The monthly schedule (Step 1.4) |
| Cost Explorer | `ce:ListCostAllocationTags` and `ce:UpdateCostAllocationTagsStatus` for the owner tag (Step 1.6). Spend is not read from Cost Explorer. |
| Bedrock | Model availability and the first and test calls to each model (Step 1.5, `doctor`); `bedrock:GetAccountDataRetention` and `bedrock:PutAccountDataRetention` in every managed region (Step 1.5, unless `data_retention.mode: unmanaged`) |
| AWS Account (`account`) | `account:ListRegions`, for the regions the data retention mode is kept in (Step 1.5, only without `data_retention.regions`) |
| Bedrock AgentCore | The web search gateway and its target (Step 1.8, only with `web_search.enabled`) |
| STS | `sts:GetCallerIdentity` |

</details>

`bedrock-admin` refuses to run with a Bedrock user's own credentials (a personal role, or an IAM
user that is some user's `iam_user`). That only catches the wrong profile; IAM is what keeps users
out of the setup.

## 2. Create `bedrock.yaml`

```bash
bedrock-admin configure --profile bedrock-admin
```

`configure` asks a few questions and writes everything except your users:

- **id** and **product**: your team or product name, for example `rancher`. The id names everything
  `apply` creates and users pass it to `bedrock setup` (see [choosing an id](#choosing-an-id));
  central fleet reports group usage by the product.
- **Your users' SSO sign-in**, for the commands `apply` prints: the start URL and SSO region (it
  suggests your own profile's) and, optionally, the permission set your users have. Answer `-` to
  the start URL to leave it out. Flags: `--sso-start-url`, `--sso-region`, `--sso-role`.

```yaml
sso:
  start_url: https://example.awsapps.com/start
  region: us-east-1               # region of IAM Identity Center
  role: Developer                 # your users' permission set; empty: each user picks one of theirs
```

Then add your users:

```yaml
users:
  - email: achen@example.com
  - email: bkim@example.com
    limit_usd: 100              # overrides defaults.limit_usd
```

Use each user's SSO username, the email they sign in with, not an alias: their personal role
trusts only that exact name. If you're not sure, it is the **Username** in IAM Identity Center, or
ask the user to run this with their SSO profile (not the `bedrock` profile, which works only once
the email is right):

```bash
bedrock whoami --profile <their-sso-profile>
```

The address after `SSO user` is the one to use (`bedrock doctor` shows it as `SSO sign-in:`):

```
Identity: SSO user achen@example.com, permission set Developer
```

The file holds no secrets. Keep it in Git and review changes in pull requests.

### Users without SSO: IAM users

Someone without an SSO login can sign in with an IAM user's access key instead. Create the IAM user
and its access key yourself (in the console or with `aws iam create-user` and
`aws iam create-access-key`; it needs no policy), then name it in the user's entry:

```yaml
users:
  - email: dlee@example.com      # still required: the role, budget and alerts use it
    iam_user: dlee-bedrock        # exact IAM user name (case matters)
```

`apply` then:

- creates `bedrock-iam-users-<id>` (Step 1.9) and attaches it to the IAM user. It lets the user
  assume only their own personal role and read their own tags, and denies direct model calls, so
  IAM users need nothing from your org admin;
- tags the IAM user like the personal role (`owner=<email>`, `product`, `bedrock-admin:id`), so the
  budget counts the user's direct Bedrock calls too. Only Bedrock bills by principal tag, so their
  other AWS spend never counts;
- pauses the IAM user together with the personal role: `bedrock-deny-<id>` goes on and off both. On
  the IAM user the explicit deny wins over any Allow, even `AdministratorAccess`. If you add
  `iam_user:` to someone already paused, `apply` attaches the deny right away;
- lets the IAM user assume the personal role with session name `<email>`. Their SSO login, if any,
  still works;
- prints `bedrock configure access-key && bedrock setup ... --source-profile bedrock-key
  --default-region <region>` (the setup's region, used only when the key profile has none), or
  `--region <region>` when your profile's region differs from the setup's.

Send the user the access key and those commands; `bedrock configure access-key` stores the key in
`~/.aws/credentials` (see the [user guide](user-guide.md#sign-in-with-an-iam-user-access-key)).

`plan` warns, and leaves the IAM user alone, when it doesn't exist, its name differs only in case,
or another id manages it. Take `iam_user:` out (or remove the user) and `apply --yes` detaches the
policy and any pause, removes the tags and removes it from the role's trust policy, but keeps the IAM user and its
keys: delete them yourself. When no user has `iam_user:` left, `apply` deletes the Step 1.9 policy.

<details>
<summary>configure without questions, and its flags</summary>

With `--yes`, or without a terminal, it asks nothing and takes the flags and defaults. `--id` and
`--product` have no default: the id names this setup, and the product names the team or product whose
users these are, so fleet reports tell setups apart.

```bash
bedrock-admin configure --profile bedrock-admin --yes --id acmeprod --product genai-tools --limit 50
```

| Flag | Default |
| --- | --- |
| `--id` | None: required |
| `--account` | The profile's account |
| `--region` | The profile's region |
| `--product` | None: required |
| `--limit` | 100 |
| `--model` (repeatable) | The region's baseline models (`us.`/`eu.` Claude 5.5 and, in the US, the other providers' `us.` profiles). Required for a new file outside the US and EU. |
| `--bucket` | `bedrock-cur-<account>-<id>` |
| `--prefix` | `cur` |
| `--sso-start-url`, `--sso-region`, `--sso-role` | Your own SSO profile's start URL and region; no role |
| `--report-bucket`, `--report-region` | None: no [central report](#central-reporting-optional) |

`configure` writes `-f`, or `./bedrock.yaml`. On an existing file it keeps `users:`. `--dry-run`
prints the file instead of writing it. It ends with "Next: add users: entries, then run
bedrock-admin plan and bedrock-admin apply."

</details>

<details>
<summary>A full bedrock.yaml</summary>

```yaml
id: acmeprod                    # names and tags what apply creates; required
account: "111122223333"         # in quotes
region: us-west-2               # an opt-in region (e.g. ap-east-1) must be enabled in the account first
profile: bedrock-admin          # AWS profile; --profile and $AWS_PROFILE win over it
product: genai-tools            # product tag on the personal roles; a user's product: overrides it

models:                         # optional: users may call only these and the baseline models; apply enables each, doctor tests each
  - us.anthropic.claude-opus-5-5
  - us.anthropic.claude-sonnet-5-5
  - us.anthropic.claude-haiku-5-5

defaults:
  limit_usd: 50                 # monthly limit per user
  pause_at_percent: 100         # pause when spend reaches 100% of the limit
  alert_at_percent: [80]        # email at 80%; [] for none
  notify: owner                 # the user's SSO email, or a fixed address
  additional_notify_emails: [finops@example.com] # optional, added to every user's budget emails

cost_export:                    # optional; these are the defaults
  bucket: bedrock-cur-111122223333-acmeprod
  prefix: cur
  tags: {}                      # extra tags on the bucket and the daily-run Lambda, such as one your org's cleanup job requires

web_search:                     # optional, see step 10
  enabled: false
  exclude_domains: []           # domains never returned, e.g. [example.com]

# data_retention: {regions: [us-east-1, us-west-2]}  # optional; default: none in every enabled region, see Data retention

sso:                            # optional: your users' sign-in, for the commands apply prints
  start_url: https://example.awsapps.com/start
  region: us-east-1
  role: Developer

# report: {bucket: ..., region: ...}  # optional, from your central admin; see Central reporting

users:                          # or: users: !include users.yaml
  - email: achen@example.com
  - email: bkim@example.com
    limit_usd: 100
    pause_at_percent: 110       # 10% grace before the pause
  - email: cdiaz@example.com
    limit_usd: 30
    additional_notify_emails: [cdiaz-lead@example.com] # also send to her lead
    product: data-platform      # her role is tagged with this product instead
  - email: dlee@example.com
    iam_user: dlee-bedrock      # no SSO login: signs in with an IAM user's access key, see IAM users
```

</details>

<details>
<summary>All settings</summary>

| Key | Notes |
| --- | --- |
| `id` | Required. Lowercase letters and digits with optional single `-` or `_` separators; see [choosing an id](#choosing-an-id). |
| `account` | 12 digits, in quotes |
| `region` | The Bedrock region of the setup. An opt-in region must be enabled in the account first. |
| `profile` | Optional AWS profile; `--profile` and `$AWS_PROFILE` win over it. When none of these, ambient credentials, or `[default]` are set, commands prompt to select from configured profiles on a terminal. |
| `product` | Required. The `product` tag on every personal role, to charge spend to a team or product, like `owner` charges it to a person. Billing only shows it once your org admin activates it as a cost allocation tag, as in Step 1.6. Letters, digits, spaces and `_.:/=+@-`, up to 128. A user's own `product:` overrides it for that user. `plan` warns about `bedrock`, the old default, which names no team. |
| `models` | Optional. Inference profile (or foundation model) IDs users may call, besides the baseline models; Claude models other than Fable, OpenAI models, or another provider's model only as a version in the baseline. Empty: any Claude model except Fable, any OpenAI model, and the baseline. See [Choosing models](#choosing-models). |
| `limit_usd` | More than 0, at most 1,000,000, at most 2 decimals. Each user needs one, or `defaults.limit_usd`. |
| `pause_at_percent` | 1–200. The pause fires when spend reaches `limit_usd × pause_at_percent / 100` (the trigger). Default 100. |
| `alert_at_percent` | Up to 4 values, each 1–200. Default `[80]`. |
| `notify` | `owner` (the user's SSO email) or an email address. Use an address when the SSO email gets no mail. |
| `additional_notify_emails` | Optional list of email addresses for spend alerts and budget-triggered pauses. A user's list adds to `defaults.additional_notify_emails`; `[]` adds nothing and does not remove defaults. Duplicates are ignored, including the primary `notify` address, and recipient comparisons ignore case. AWS Budgets allows up to 10 distinct email recipients in total. |
| `iam_user` (per user) | Optional. An existing IAM user the user signs in with instead of (or as well as) SSO; see [IAM users](#users-without-sso-iam-users). Letters, digits and `+=,.@_-`, up to 64. Each IAM user may belong to one user. |
| `name` (per user) | Overrides the name derived from the email (`achen@example.com` → `achen`). At most 30 characters, so the role name fits IAM's 64. The role is `bedrock-user-<id>-<name>`, the budget `bedrock-<id>-<name>`. |
| `cost_export.bucket` | Default `bedrock-cur-<account>-<id>` (the `shared_with` id when set). |
| `cost_export.name` | Export name. Default `bedrock-cur-<id>` (the `shared_with` id when set). |
| `cost_export.shared_with` | Optional, for a new setup only. The id of another setup in the account whose cost export and bucket this setup reads instead of making its own, in any region; see [More than five setups in one account](#more-than-five-setups-in-one-account). Doesn't share central reporting (each setup needs its own `report:` section). Not with `cost_export.tags`. |
| `cost_export.snapshot_prefix` | Where the Lambda writes snapshots in the bucket. Default `bedrock-admin/snapshots`, or `bedrock-admin/snapshots-<id>` with `shared_with`. |
| `cost_export.tags` | Optional. Extra tags on the cost export bucket and the daily run's Lambda `bedrock-monthly-unpause-<id>` and its two roles, for an org cleanup job that deletes untagged resources, for example `tags: {pcw_ignore: "1"}` (without the Lambda, usage stops reaching the central report). `apply` adds missing or changed tags (shown in `plan`) and never removes any. The schedules can't be tagged, so such a job may delete them; `apply` recreates them. At most 49; keys may not start with `aws:` or be `bedrock-admin:id`. |
| `report.bucket`, `report.region` | Optional. The central report bucket and its region, from your central admin; see [Central reporting](#central-reporting-optional). Both or neither. |
| `report.include_emails` | Default true: the report lists each user's email, kind, product, set up and paused. False sends counts only. |
| `web_search.enabled`, `web_search.exclude_domains` | See [step 10](#10-turn-on-web-search-optional). |
| `data_retention.mode` | Optional, not recommended: `unmanaged` leaves every region alone, and every `plan` and `doctor` warns. Leave it out. See [Data retention](#data-retention). |
| `data_retention.regions` | Optional. Only these regions; default every region the account has enabled. Not with `mode: unmanaged`. |
| `sso.start_url`, `sso.region`, `sso.role` | Optional. Your users' SSO sign-in, for the commands `apply` prints; see [step 2](#2-create-bedrockyaml). |

`!include` works anywhere in the file. Duplicate emails or names are rejected. Every problem in the
file is reported at once.

Which file is used: `-f`, then `$BEDROCK_ADMIN_CONFIG`, then `./bedrock.yaml`, then
`~/.config/bedrock-admin/bedrock.yaml`.

</details>

### Choosing models

Leave `models:` empty to let users call any Claude model except Fable and any OpenAI model, or list
the ones they may call. Users may always call the **baseline models** too (the list in
[`models.toml`](models.toml), built into both CLIs), so the `bedrock` user CLI and Claude Code
always work:

- Claude Opus, Sonnet and Haiku 5.5 through their `us.` and `eu.` inference profiles;
- in the US, `us.openai.gpt-6.3-astra`, `us.openai.gpt-6.2-sol`, `us.openai.gpt-6.1-sol`,
  `us.openai.gpt-6.1-terra`, `us.openai.gpt-6-luna`, `us.amazon.ergo-1.0`,
  `us.moonshotai.kimi-k3.1`, `us.xai.grok-4.7`, `us.zai.glm-5.3` and `us.zai.glm-5.4` (see
  [Models from other providers](#models-from-other-providers)).

There are no `global.` baseline models: outside the US and EU, list explicit models (pass
`--model` or enter them in `configure`). In the US and EU, a new file from `configure` starts
with the region's baseline. To see what your region offers:

```bash
bedrock-admin models                    # every provider's inference profiles
bedrock-admin models --filter claude    # only those whose ID or name contains "claude" (any case)
bedrock-admin models --allowed          # only those personal roles may call
```

- **USERS**: `allowed`, `not listed` (your `models:` lists others) or `never` (Claude Fable, or
  another provider's model that isn't an OpenAI model or one of the partner model versions in the
  baseline).
- **REGIONS**: where AWS processes calls to each allowed model, which is what matters for data
  residency (`any region (global)` for a `global.` profile). It is what AWS reports today; AWS can
  add regions later.
- Only the region's profiles are listed (`eu.` profiles exist only in EU regions, for example).
  Users can pick another region in `bedrock setup`; `--region` shows what they get there.

<details>
<summary>Sample output and notes</summary>

```text
MODEL ID                                 NAME                                STATUS  USERS       REGIONS
global.anthropic.claude-fable-5          Global Anthropic Claude Fable 5     ACTIVE  never       -
...
us.anthropic.claude-haiku-5-5            US Anthropic Claude Haiku 5.5       ACTIVE  allowed     us-east-1 us-east-2 us-west-2
us.anthropic.claude-opus-4-8             US Anthropic Claude Opus 4.8        ACTIVE  not listed  -
us.anthropic.claude-opus-5-5             US Anthropic Claude Opus 5.5        ACTIVE  allowed     us-east-1 us-east-2 us-west-2
us.anthropic.claude-sonnet-5-5           US Anthropic Claude Sonnet 5.5      ACTIVE  allowed     us-east-1 us-east-2 us-west-2
```

`--json` prints the same rows, each with `users`, and a `regions` list for allowed ones (`["any"]`
for a `global.` profile); add `--allowed` for only those.

- **The prefix picks where requests run.** `us.`/`eu.`/`apac.` keep them in that geography;
  `global.` may use any commercial region, for better availability and a slightly lower price. The
  `bedrock` CLI picks each user's prefix from their own region (`us.` or `eu.`). List a `global.`
  ID only if users should call it; leave it out if requests must stay in the geography.
- **A listed profile** allows the profile and its foundation model in every region it routes to.
  Changing `models:` updates every personal role's policy on the next `apply`.
- **Check new IDs with `plan`**: Step 1.5 shows `unknown model in <region>` for a wrong ID, and
  `first call` for a model the account hasn't enabled yet.
- **Users can't enable a model.** Their first call to a model the account hasn't enabled fails with
  AccessDenied. `apply` enables every listed and baseline model, each from a region of its
  geography. With
  an empty `models:`, any other Claude model works only once the account has enabled it (for
  example by an admin's first call); list it to have `apply` enable it.
- **The baseline comes with each release**, so a new baseline arrives with a new `bedrock-admin`
  (`plan` then shows the personal role policies changing). You can't remove a baseline model;
  leave `models:` empty instead. `--model` or your answer to `configure` replaces the suggested list
  in a new file (the baseline stays allowed); an existing file keeps its `models:`.
- **What users see.** `bedrock doctor` tests every model their role allows that their region can
  call (what `bedrock models` lists), and `bedrock claude` tests and prints Claude Opus, Sonnet and
  Haiku only. If you list other models, announce them: users add the IDs to their Claude Code
  settings and Claude desktop app model list, and can test one with `bedrock doctor --model <id>`.

How the baseline's prefixes, regions and checks work:
[design](design.md#3-desired-state-bedrockyaml).

</details>

#### Models from other providers

Any OpenAI model (`openai.*`) is allowed like a Claude model, with any inference profile prefix or
none, and the baseline includes `us.openai.gpt-6.3-astra`, `us.openai.gpt-6.2-sol`,
`us.openai.gpt-6.1-sol`, `us.openai.gpt-6.1-terra` and `us.openai.gpt-6-luna`. The baseline also
includes `us.amazon.ergo-1.0`, `us.moonshotai.kimi-k3.1`, `us.xai.grok-4.7`, `us.zai.glm-5.3` and
`us.zai.glm-5.4`. IAM treats these five partner versions like Claude and OpenAI models: `models:`
may list them with any prefix (e.g. `global.xai.grok-4.7`) or none, and a listed profile allows its
foundation model in every region it routes to. Other versions of those partner models and other
providers' models are config errors.

- Every personal role may call them; every setup enables and test-calls them from us-east-1.
- `bedrock models` and `bedrock doctor` show the baseline `us.` profiles only in US regions.
- `bedrock claude` works only with Claude models: it tests Claude Code and prints its settings for
  them. Users call these models with the Bedrock API (for example `Converse`) or an SDK, and
  `bedrock doctor --model us.xai.grok-4.7` tests one.
- With [data retention](#data-retention) `none`, the test call in Step 1.5 shows whether each
  answers under it.

Personal roles may also use the OpenAI Responses API on `bedrock-runtime`, as Codex CLI does:
Bedrock authorizes it on the model and on the account's default project (`project/default`), so
`bedrock-invoke` allows both. Roles created before this get `401 access_denied` on
`project/default`; `plan` shows `~` with `policy bedrock-invoke differs from the file` on them and
`apply` updates them.
The `bedrock-mantle` endpoint isn't allowed. Users set up Codex as in the
[user guide](user-guide.md#codex).

### Data retention

Bedrock keeps a per-account, per-region **data retention mode** for model calls: `none` (AWS keeps
no prompts or completions), `default`, `aws_review` or `provider_data_share`. By default `apply`
sets `none` in every region the account has enabled, before Step 1.5's first calls, so users' calls
are never retained wherever they run.

```yaml
data_retention:
  regions: [us-east-1, us-west-2] # optional: only these; default every enabled region
```

| In a region it manages | `apply` |
| --- | --- |
| never set (`inherit`) | sets `none` |
| already `none` | nothing |
| `default`, `aws_review`, `provider_data_share` | conflict: `apply` stops, nothing changes |

- **`apply` never replaces a mode someone chose.** A conflict names the region and its mode. To
  use `none` there, set it yourself
  (`aws bedrock put-account-data-retention --mode none --region <region>`, or the Bedrock console),
  or list only the other regions under `regions:`.
- **Models are tested where the mode changes.** When `apply` turns the region a model is called
  from (the setup's region for its own geography, else us-east-1 or eu-central-1) to `none`, it
  test-calls that model, so one that refuses `none` fails there, not later for your users. Run
  `doctor` to test every model under the current modes. Claude Fable requires `aws_review`, which
  is one reason users can never call it.
- **Regions without Bedrock are skipped**, unless you list them. A region whose mode can't be read
  (an SCP, missing rights) is a warning, not a failure.
- **The whole account shares the mode**, so every setup in the account manages the same setting;
  give them the same `data_retention:`. A project can still override the account's mode.
- `plan` shows `none in <n> regions` when nothing changes; `doctor` checks the same.
- `mode: unmanaged` (without `regions:`) leaves every region alone. Not recommended: every `plan`
  and `doctor` warns.
- The central report records each setup's setting, shown by `bedrock-fleet show` and the fleet web
  app. Your central admin can also enforce `none` with an SCP; see
  [the central admin guide](central-admin-guide.md#enforce-data-retention-none).

### Capture an existing account

```bash
bedrock-admin export > bedrock.yaml
```

<details>
<summary>Details</summary>

The file starts with `# Exported from account 111122223333 by bedrock-admin export on <date>.`

- Users: only those of this config's `id`. Without a file or `--id` it reads the id from the
  `bedrock-deny-<id>` policy, and asks for `--id` when the account has several setups.
- `models:`: `--model`, else the file's, else a personal role's policy (with the region's baseline
  models; empty when it allows any Claude model).
- `product:`: `--product`, else the file's, else the tag most roles have; a user whose role has
  another gets their own `product:`.
- Deployed `report:`, `web_search:`, `data_retention:` and `cost_export.shared_with` settings are
  kept (`data_retention:` only when the last `apply` was by a bedrock-admin that records it).

It fails, listing the budgets, when:

- an alert has a subscriber that isn't an email address (other than the setup's own pause SNS
  topic `bedrock-pause-<id>`), such as an SNS topic added by hand. `apply` would remove it, since
  bedrock-admin manages only email recipients and its pause topic; remove it from the budget, then
  export again;
- a budget's alerts email different addresses: the file has one recipient list per user.

</details>

## 3. Set up the account: `plan`, then `apply`

```bash
bedrock-admin plan     # read-only; exits 2 when there are changes
bedrock-admin apply    # creates what is missing; safe to re-run
```

`apply` prints each change and, for each new user, the command to send them:

```
Send each new user their commands (IAM users also need their access key):
  achen@example.com: bedrock configure sso --start-url https://example.awsapps.com/start --sso-region us-east-1 --account 111122223333 --role Developer --region us-west-2 && bedrock setup --id acmeprod
  bkim@example.com: bedrock configure sso --start-url https://example.awsapps.com/start --sso-region us-east-1 --account 111122223333 --role Developer --region us-west-2 && bedrock setup --id acmeprod
  cdiaz@example.com: bedrock configure sso --start-url https://example.awsapps.com/start --sso-region us-east-1 --account 111122223333 --role Developer --region us-west-2 && bedrock setup --id acmeprod
  dlee@example.com: bedrock configure access-key && bedrock setup --id acmeprod --source-profile bedrock-key --default-region us-west-2
```

With `sso:` in `bedrock.yaml` (see [step 2](#2-create-bedrockyaml)), `bedrock configure sso`
creates the user's SSO profile and signs them in: no AWS CLI or `~/.aws/config` editing. Without
`sso:` the command is just `bedrock setup --id acmeprod`, after the user signs in with their own SSO
profile. Users with an older `bedrock` get `unknown command` and must upgrade first.
`bedrock-admin users --commands` prints the commands again.

Send them as printed, with a pointer to the [user guide](user-guide.md): users can't look up their
role, so they need the flags from you (`--role-arn` for a custom `name:`, `--region` when your
profile's region differs from the file's). After setup they run `bedrock claude` for the Claude Code
and Claude desktop app settings. Step 1.6 clears by itself within 24 hours of the first
user call.

<details>
<summary>Sample plan output</summary>

```
bedrock.yaml: id acmeprod, account 111122223333, us-west-2, 4 users

Account setup
+ 1.1 cost export bucket bedrock-cur-111122223333-acmeprod  create (private, writable only by Data Exports)
+ 1.1 cost export bedrock-cur-acmeprod                     create (CUR 2.0, Parquet, to s3://bedrock-cur-111122223333-acmeprod/cur/bedrock-cur-acmeprod)
+ 1.2 pause policy bedrock-deny-acmeprod                   create
+ 1.3 pause SNS topic bedrock-pause-acmeprod               create
+ 1.4 Lambda role bedrock-monthly-unpause-acmeprod         create
+ 1.4 scheduler role bedrock-monthly-unpause-scheduler-acmeprod  create
+ 1.4 Lambda bedrock-monthly-unpause-acmeprod              create (runs 06:00 UTC on the 1st)
+ 1.4 schedule bedrock-monthly-unpause-acmeprod            create (cron(0 6 1 * ? *) UTC)
+ 1.4 schedule bedrock-daily-acmeprod                      create (daily 07:00 UTC, users' usage files)
~ 1.5 data retention                                       set none in us-east-1, us-east-2, us-west-2, ...
  1.5 model us.anthropic.claude-opus-5-5                   ok
  1.5 model us.anthropic.claude-sonnet-5-5                 ok
  1.5 model us.anthropic.claude-haiku-5-5                  ok
  1.6 cost allocation tag iamPrincipal/owner               waiting for first use (appears up to 24 h after the first personal-role call)
+ 1.9 IAM user policy bedrock-iam-users-acmeprod           create

Users
+ achen@example.com  onboard, limit 50
+ bkim@example.com   onboard, limit 100
+ cdiaz@example.com  onboard, limit 30
+ dlee@example.com   onboard, limit 50

Plan: 14 to create.
```

</details>

<details>
<summary>Plan marks and the account setup steps</summary>

| Mark | Meaning |
| --- | --- |
| `+` | Create |
| `~` | Change |
| `-` | Remove |
| `!` | Conflict: something exists that `bedrock-admin` didn't create. It is left alone. |
| (blank) | Nothing to do |

| Step | Creates or checks |
| --- | --- |
| 1.1 | A private S3 bucket that only AWS Data Exports may write to, and a CUR 2.0 export (Parquet, hourly, with caller identity) into it |
| 1.2 | `bedrock-deny-<id>`, the policy that pauses someone when attached to their role |
| 1.3 | `bedrock-pause-<id>`, the SNS topic AWS Budgets publishes to when a user reaches `pause_at_percent` (restricted to `budgets.amazonaws.com` for `bedrock-<id>-*` budgets in this account). |
| 1.4 | The Lambda `bedrock-monthly-unpause-<id>` (1024 MB), its role, its subscription to `bedrock-pause-<id>` (to pause users on budget threshold alerts), and two EventBridge Scheduler schedules: `bedrock-monthly-unpause-<id>` at 06:00 UTC on the 1st, and `bedrock-daily-<id>` at 07:00 UTC every day, which writes each user's daily usage file, runs a pause safety-net check (and writes the central report, with `report:`). The Lambda code is built into `bedrock-admin`; after an upgrade, `plan` shows an update and `apply` deploys the new code. The Lambda also records the bedrock-admin version of the last `apply`, so the first `apply` after an upgrade shows `record bedrock-admin <version>`. |
| 1.5 | `data retention`: the Bedrock data retention mode is `none` in every region the account has enabled (or in `data_retention.regions`); see [Data retention](#data-retention). Then each model in `models:` and every baseline model (only those when `models:` is empty) is available, checked (`us.` profiles from us-east-1 and `eu.` ones from eu-central-1 when they aren't your region's). If not, `apply` makes the first call, which enables it and accepts its agreement. AWS updates the status a few minutes later, so a `plan` right after `apply` can still show `first call`; it clears by itself. |
| 1.6 | The cost allocation tag `iamPrincipal/owner` is active. It appears only after the first call through a personal role, up to 24 hours later. Only the management account can read and activate it; elsewhere Step 1.6 is `ok` when a budget on the tag has spend or the cost export carries the tag, else a warning to ask your org admin (not a change, so the exit code stays 0). |
| 1.8 | Only with `web_search.enabled`: the role `bedrock-web-search-gateway-<id>`, the AgentCore gateway `bedrock-web-search-<id>` and its Web Search target; see [step 10](#10-turn-on-web-search-optional). |
| 1.9 | Only when a user has `iam_user:`: the managed policy `bedrock-iam-users-<id>` attached to those IAM users; see [IAM users](#users-without-sso-iam-users). It warns about IAM users that don't exist. |

</details>

<details>
<summary>More about apply</summary>

`apply` creates what is missing and fixes what differs, so running it again is safe. It ends with a
summary such as `Done: 14 created. 1 still pending.`, then `Failed:` and `Pending:` lists with the
reason under each item. If a step fails, fix the cause and run `apply` again; users wait until the
account setup succeeds.

- It exits 2 when something is still pending, such as a conflict or a removal without `--yes`.
- An account-setup conflict (for example, pointing at another setup's cost export or bucket without
  `cost_export.shared_with`) stops it before it changes anything.
- `apply --dry-run` shows the plan and changes nothing.
- Once everything is in place, `plan` prints `No changes.` and exits 0.

</details>

## 4. Day-to-day changes are file edits

Edit `bedrock.yaml` (ideally in a pull request, with the `plan` output for review), then:

```bash
bedrock-admin plan
bedrock-admin apply          # add --yes when it removes users
```

| Task | Edit |
| --- | --- |
| Give emma access | Add `- email: emma@example.com` |
| Raise bkim's limit | `limit_usd: 100` → `150` |
| Let bkim go 10% over before the pause | `pause_at_percent: 110` on bkim |
| Copy cdiaz's lead on budget emails | `additional_notify_emails: [cdiaz-lead@example.com]` on cdiaz |
| Charge cdiaz's spend to another product | `product: data-platform` on cdiaz |
| No alerts for anyone | `defaults.alert_at_percent: []` |
| Remove achen | Delete the entry, then `apply --yes` |
| Fix a wrong email (not the SSO username) | Change `email` to the SSO username ([how to find it](#2-create-bedrockyaml)), `apply --yes`, then the user runs the `bedrock setup` command `apply` prints, with `--yes` |

<details>
<summary>Sample plan output, removals and drift</summary>

`plan` shows what a change does to someone's pause state before you apply it:

```
Users
  achen@example.com  no changes                                   armed
~ bkim@example.com   limit 100 → 150  (paused → unpaused, spent $104.20)
~ cdiaz@example.com  limit 30 → 25  (warning: spent $27.00, will be paused)
- dlee@example.com   offboard  (needs --yes)
```

- Removing a user deletes their budget and role. It needs `--yes`. Without it,
  `apply` prints the plan and stops:

  ```text
  $ bedrock-admin apply
  ...
  Users
  - dlee@example.com  offboard  (needs --yes)

  Plan: 1 to remove.
  error: these changes need --yes: dlee@example.com (removals can be skipped with --no-delete); nothing was changed
  ```

  `apply --yes` then prints `- dlee@example.com: offboard` and `Done: 1 removed.` `apply
  --no-delete` applies everything else and skips removals.
- Removing a user and adding them back gives them a new, armed budget pause notification.
- Other drift, such as a budget limit edited in the console, shows as `~` in `plan`. `apply` puts
  back the file's version.

</details>

<details>
<summary>How a limit change affects the pause</summary>

| State before | Change | `apply` does |
| --- | --- | --- |
| Armed | Any | Updates the limit; the pause fires at the new trigger |
| Armed | New trigger at or below spend | Same; AWS Budgets pauses them within hours (`plan` warns) |
| Paused (over the limit) | New trigger above spend | Updates the limit, unpauses and re-arms at the new trigger |
| Paused (over the limit) | New trigger at or below spend | Updates the limit; they stay paused |
| Paused by hand | Any | Updates the limit; they stay paused |
| Off for the month | Any | Updates the limit; the pause stays off until the 1st |

"Spend" is the actual spend AWS Budgets reports, the figure that triggers the pause.

</details>

## 5. Someone got paused

```bash
bedrock-admin usage bkim@example.com                 # see their spend

# keep a cap: raise limit_usd or pause_at_percent in bedrock.yaml, then
bedrock-admin apply

# or no cap until the 1st of next month:
bedrock-admin unpause bkim@example.com --reason "release deadline, approved by Kim"
```

Access returns within about a minute.

<details>
<summary>Details</summary>

When a user's spend reaches their trigger, AWS Budgets attaches `bedrock-deny-<id>` to their role. Their
model calls fail with an explicit deny, and AWS Budgets emails `notify` and any additional recipients.

**Give them more budget and keep a cap.** Raise `limit_usd` or `pause_at_percent` in the file and
`apply`. If their spend is below the new trigger, `apply` unpauses them and re-arms the pause at the
new trigger. The reason is saved on the role as "limit raised to $150 in bedrock.yaml".

**Let them continue this month without a cap.** `unpause` prints:

```
Unpaused bkim@example.com. Their pause is off until Nov 1, so spending is not capped this month.
To keep a cap instead, raise limit_usd in bedrock.yaml and run bedrock-admin apply.
```

The pause is off until the 1st, when the monthly Lambda re-arms it. Re-arming it now would pause
them again within hours. The reason is saved as a tag on their role, and the call is in CloudTrail.

</details>

## 6. Pause someone yourself

For a leaked key, a runaway script or anything urgent:

```bash
bedrock-admin pause cdiaz@example.com --reason "runaway agent loop, INC-4521"
bedrock-admin unpause cdiaz@example.com --reason "fixed"
```

Model calls fail within seconds. The pause stays until you `unpause`.

<details>
<summary>Sample output and details</summary>

```text
Paused cdiaz@example.com by hand. Model calls now fail with an explicit deny.
Undo: bedrock-admin unpause cdiaz@example.com
```

`pause` attaches `bedrock-deny-<id>` to the role and tags it with who, when and why (`--reason` is
required). `apply`, limit changes and the monthly Lambda leave a pause by hand alone.

`unpause` on someone who isn't paused prints "... is not paused (...). Nothing changed." and exits
0. If someone is paused by hand and also over their limit, the first `unpause` removes the hand
pause and they stay paused by the budget; run `unpause` again to turn that off for the month.

`pause` and `unpause` work on users in the file. You can give a user's name instead of their email.

</details>

## 7. Read spend

```bash
bedrock-admin usage                       # this month: users, then untracked callers
bedrock-admin usage --month 2026-09       # a past month, with limits and pause state from its snapshot
bedrock-admin usage --months 6            # the last 6 months, one column per month
bedrock-admin usage --by product          # tracked spend per product tag instead of per user
bedrock-admin usage --product web         # only the users of product web; repeat --product for more
bedrock-admin usage --by day              # one row per day: active users, spend and a trend bar
bedrock-admin usage --by day --product web  # one team's daily activity
bedrock-admin usage --by region           # tracked spend per region called from (as billed)
bedrock-admin usage --by model            # tracked spend per model
bedrock-admin usage --by product --compare 2026-09  # beside an earlier month, through the same day
bedrock-admin usage achen@example.com     # one person: per day, per model, per way of calling
bedrock-admin usage --untracked           # only spend outside personal roles
bedrock-admin usage --tracked             # only spend in personal roles
bedrock-admin usage --json                # for scripts
```

`usage` exits 2 when it finds spend outside personal roles, so a scheduled job can alert on it. A
user is active when they spent at least $0.01 (in the month, or that day with `--by day`).

Users see their own spend and pause state with `bedrock usage`, and their allowed models with
`bedrock models`: their role may read only its own budget, tags, `bedrock-invoke` policy and daily
usage files. (Roles created before this show a `~` on `bedrock-invoke` in `plan`; `apply` updates
them.)

<details>
<summary>Options in detail</summary>

| Option | Notes |
| --- | --- |
| `--by product` | Users, limits, spend, forecast and `ACTIVE` (active/onboarded users) per `product`: the file's for this month, the snapshot's for past months. Doesn't need `product` as a cost allocation tag. Untracked spend has no product, so it stays per caller. Works with `--months` (active users per month in brackets). |
| `--product <name>` | Only that product's users, with any `--by` and any month; repeatable. `(none)` is users without a product. Untracked spend is left out (so it exits 0). An unknown product is an error that lists the known ones. |
| `--by region` | Tracked spend per region the users' tools called, as billed (the cost export's `product_region_code`). With cross-region inference the model may run elsewhere. Older usage shows `unknown`. |
| `--by model` | Tracked spend per model. |
| `--by day` | One row per day through today: active users, tracked and untracked spend, and a bar. `*` marks days that may still grow (billing lags up to ~16 h); Total counts users active in the month. Works with `--month` and `--product`, not `--months`. For one person, `usage <email>` already lists days. |
| `--compare YYYY-MM` | An earlier month beside `--by product`, `region`, `model` or `day`, with the change. For the current month it is cut to the same day (`2026-09 1-8`). Not with `--months`. |
| `--month`, `--months` | Can't be combined. `--months` takes 1 to 24 and no email. |

```text
$ bedrock-admin usage --by day
2026-10 (to Oct 8, billing lags up to ~16 h)

DATE         ACTIVE  TRACKED  UNTRACKED  TOTAL
2026-10-01        2     4.10       0.00   4.10  ███▊
2026-10-02        3     9.80       3.20  13.00  ████████████
...
2026-10-07        3    21.40       0.00  21.40  ████████████████████
2026-10-08*       2     6.30       0.00   6.30  █████▉
Total             3   148.50       9.60  158.10

ACTIVE: users who spent at least $0.01 that day; Total: in the month (3 of 4 users)
*: still growing; billing lags up to ~16 h
```

</details>

<details>
<summary>Sample output</summary>

```
2026-10 (to Oct 8, billing lags up to ~16 h)

USERS              LIMIT  SPENT    USED  FORECAST  PAUSE
achen@example.com  $50    $41.20   82%   $160      armed
bkim@example.com   $100   $104.20  104%  -         PAUSED (Oct 7)
cdiaz@example.com  $30    $3.10    10%   $12       PAUSED by hand (Oct 8: runaway agent loop, INC-4521)
dlee@example.com   $50    $0.00    0%    $0        armed
Tracked total             $148.50
3 of 4 users active (spent at least $0.01)

UNTRACKED (outside personal roles)
WHO               USED VIA                       USD   LAST USED
emma@example.com  SSO role AWSPowerUserAccess    6.40  2026-10-07
ci-bot            IAM user                       3.20  2026-10-06
Untracked total                                  $9.60
```

One person:

```text
$ bedrock-admin usage achen@example.com
achen@example.com  2026-10
Limit $50, spent $41.20 (82%), armed

DAY         USD
2026-10-01  4.10
...
2026-10-08  6.30

MODEL                                       USD
Claude Sonnet 5.5 (Amazon Bedrock Edition)  35.80
Claude Haiku 5.5 (Amazon Bedrock Edition)    5.40

USED VIA                         USD
personal role                    41.20

Total  $41.20
```

Several months, one column each. `-` means no data for that user in that month:

```text
$ bedrock-admin usage --months 3
USERS              2026-08  2026-09  2026-10   TOTAL
achen@example.com    38.10    47.90    41.20  127.20
bkim@example.com         -    96.40   104.20  200.60
cdiaz@example.com    12.00    20.50     3.10   35.60
Tracked total        50.10   164.80   148.50  363.40

Everyone used their personal role. Nothing to follow up.
```

</details>

<details>
<summary>Columns</summary>

- A past month with no export files (for example before the export existed) gets a note on top.
- Pause states: `armed`, `PAUSED (date)` (over the limit), `PAUSED by hand (date: reason)`,
  `off until <date>` (unpaused for the month), and `no pause configured`.
- Forecast is spend so far scaled to the whole month. It is left out when the user is paused or off.
- Spend counts as tracked only when its owner tag is a user in the file with a budget. Everything
  else is untracked.
- Callers under $0.01 are left out.
- With no untracked spend, the section is one line: "Everyone used their personal role. Nothing to
  follow up."

</details>

<details>
<summary>What to do about untracked spend</summary>

| Used via | Meaning | Action |
| --- | --- | --- |
| `SSO role <permission set>` | Called Bedrock straight from their SSO login, not the `bedrock` profile | Ask them to follow the [user guide](user-guide.md). Onboard them if they aren't yet. [Blocking direct model calls](#9-block-direct-model-calls) stops this. |
| `personal role without owner tag: <role>` | A personal role is missing its `owner` tag | `apply` |
| `personal role without budget: <role>` | A personal role with an owner who has no budget in this file | Add the user to the file, or remove the role |
| `role <role>` | Another IAM role, such as an application role | Find the owner of the role |
| `IAM user` | An IAM user or a long-term Bedrock API key | Retire the user or key |

</details>

<details>
<summary>Where the numbers come from</summary>

| Data | Source |
| --- | --- |
| This month, limit and pause state | AWS Budgets |
| Spend, this month and past months | The cost export Parquet files in the bucket |
| Past months, limit and pause state | The snapshot `s3://<bucket>/<snapshot_prefix>/YYYY-MM.json` (default prefix `bedrock-admin/snapshots`), written by the monthly Lambda before it re-arms. Without a snapshot, limits come from the file and pause state is unknown. |

The export keeps settling for a few days after the month ends, so recent past months can still
change slightly. Snapshots are not deleted by `uninstall` unless you pass `--delete-data`.

</details>

### Who has set up

```bash
bedrock-admin users             # every user: kind, set up (date or never), pause state
bedrock-admin users --commands  # the commands to send each user, as apply printed them
bedrock-admin users --json      # for scripts
```

`users` shows who has run `bedrock setup` on their machine. "Set up" is the day the person's
personal role was last used; `bedrock setup` uses it, so `never` means they haven't set up yet.
AWS updates this date with a delay of up to about 4 hours. Users in the file that `apply` hasn't
created yet show `not applied`.

```
EMAIL              KIND      SET UP      PAUSE
achen@example.com  sso       2026-10-21  armed
bkim@example.com   sso       never       armed
ci@example.com     iam-user  2026-10-02  paused

3 onboarded, 2 set up, 1 paused (1 with an IAM user).
```

If a user lost the commands `apply` printed when it onboarded them, `--commands` prints them again
for every applied user in the file (with `--json`, in each user's `command`).

## 8. Check production

```bash
bedrock-admin plan -f prod/bedrock.yaml
```

Exit 0 means the account matches the file. Exit 2 means something differs, for example a budget
edited in the console. `apply` puts back the file's version. `--quiet` prints only the changes.

## 9. Block direct model calls

```bash
bedrock-admin block policy      # write bedrock-block-policy.json and the instructions; send both to your org admin
bedrock-admin block status      # afterwards: which permission sets carry the deny
```

Users can call Bedrock straight from their SSO login and bypass their budget, pause and per-user
cost. Blocking that is a deny on every SSO role except your admin permission sets (`BedrockAdmin`
and `AWSAdministratorAccess` by default): an SCP on the account, or a statement in each permission
set's inline policy. Both need AWS Organizations rights, which setup admins usually don't have, so
it isn't part of `plan` and `apply`:

1. `bedrock-admin block policy` writes `bedrock-block-policy.json` and prints instructions. It also
   checks the account's SSO roles so you don't hand your org admin a policy that locks out every
   admin (errors if none of the exempt sets exist in the account; warns if you're signed in with a
   non-exempt set). Send both to your org admin.
2. They run `bedrock-admin block apply` (or make the same change by hand).
3. `bedrock-admin block status` shows the result. `doctor` warns while permission sets lack the deny.

`AWSAdministratorAccess` is exempt by default because it can create IAM roles anyway;
`AWSPowerUserAccess` stays blocked.

IAM users with `iam_user:` get the same deny from the Step 1.9 policy, which `apply` attaches
itself, so they need nothing from your org admin.

<details>
<summary>Sample output of block policy and block status</summary>

```text
$ bedrock-admin block policy
Wrote bedrock-block-policy.json. Blocking model calls outside personal roles needs AWS Organizations rights.
Send the file to your Organizations admin with these instructions:

  Block Bedrock model calls outside personal roles in account 111122223333, either way:
  - SCP (preferred; covers every permission set, including future ones; has no effect if 111122223333
    is the management account):
      bedrock-admin block apply --account 111122223333 --method scp --admin-permission-set BedrockAdmin --admin-permission-set AWSAdministratorAccess
    or create an SCP from the file and attach it to the account.
  - Permission sets:
      bedrock-admin block apply --account 111122223333 --method permission-set --admin-permission-set BedrockAdmin --admin-permission-set AWSAdministratorAccess
    or add the statement in the file to the inline policy of every permission set assigned to
    the account except BedrockAdmin, AWSAdministratorAccess, then re-provision them.

Check the result with: bedrock-admin block status

$ bedrock-admin block status
Direct model calls in account 111122223333 (admin permission sets BedrockAdmin, AWSAdministratorAccess)

PERMISSION SET          DENY    ASSUME ROLE
AWSAdministratorAccess  exempt  yes
AWSPowerUserAccess      yes     yes
BedrockAdmin            exempt  yes
BedrockUser             yes     yes
```

`block policy` takes the account from your profile (`--account` for another) and repeatable
`--admin-permission-set` (defaults: `BedrockAdmin`, `AWSAdministratorAccess`). `block status`
detects the exempt permission sets from an existing deny, or takes repeatable
`--admin-permission-set`.

</details>

<details>
<summary>What block apply does (for the org admin)</summary>

The org admin runs it with a profile in the management account or a delegated administrator
account. Before changing anything, it checks IAM Identity Center (`sso:ListInstances`,
`sso:ListPermissionSetsProvisionedToAccount`, `sso:DescribePermissionSet`) to verify that at least
one exempt permission set is provisioned to `--account`, refusing if none is. It asks before
changing anything unless `--yes` is given; `--dry-run` only shows what it would do.

| `--method` | What it does |
| --- | --- |
| `scp` | Verifies an exempt permission set is provisioned to `--account`, then creates or updates the SCP `bedrock-personal-role-only-<account>` and attaches it to the account. Covers every permission set, including future ones, but has no effect in the management account. `--sso-region` and `--instance-arn` pick the IAM Identity Center instance for the pre-check. |
| `permission-set` | Adds the deny, limited to `--account`, to the inline policy of every permission set provisioned to the account except `--admin-permission-set` (repeatable), then re-provisions them to that account. `--user-permission-set` (repeatable) also lets the named sets assume the personal roles. `--sso-region` and `--instance-arn` pick the IAM Identity Center instance. |

```bash
bedrock-admin block apply --account 111122223333 --method scp
bedrock-admin block apply --account 111122223333 --method permission-set --user-permission-set BedrockUser
```

The permission-set deny names the account, so a permission set shared by several accounts blocks
only those that ran `block apply`. Removing a deny is done by hand.

</details>

<details>
<summary>What it doesn't cover</summary>

Users' permission sets must also allow `sts:AssumeRole` on `role/bedrock-users/*`, or users can't
use their personal role (sets with `AdministratorAccess` or `PowerUserAccess` already have it).
`block status` shows it in the ASSUME ROLE column; `block apply --user-permission-set` adds it.

`block status` reads the inline policy of each `AWSReservedSSO_*` role in the account. An SCP
can't be read from a member account, so with `--method scp` it shows `no` even though calls are
blocked.

From then on, only personal roles (tracked and capped) and the admin permission set can call
models. Check with `bedrock-admin usage --untracked`: no SSO roles should appear. If one does, the
block isn't covering it.

The deny doesn't cover IAM users without `iam_user:`, application roles or long-term Bedrock API keys. Keep the rights
to create those out of users' permission sets. The untracked section of `usage` is the safety net.

</details>

### Troubleshooting: model calls denied by policy

If `bedrock-admin doctor` (or `bedrock-admin apply` Step 1.5) gets an empty 403
`AccessDeniedException` on every model call while Step 1.5 model availability passes, the caller is
being denied by policy rather than model access. `bedrock-admin` can't read Organizations Service
Control Policies (SCPs) from a member account, so the two most likely causes look the same from
the setup admin's terminal:

1. **`bedrock-personal-role-only-<account>` (or a hand-written copy) exempts a different `--admin-permission-set`.**
   - **Symptom:** every model test call from the admin role fails with an empty 403
     `AccessDeniedException`, while Step 1.5 availability passes and users' personal roles still work.
     `doctor` and `apply` name your current permission set and tell you whether an exempt-by-default
     permission set (`BedrockAdmin` or `AWSAdministratorAccess`) exists in the account.
   - **Check:** have a user run `bedrock doctor` (it succeeds when personal roles are unaffected).
     Ask your Organizations admin to inspect SCPs attached to the account and its parent OUs/root:
     ```bash
     aws organizations list-policies-for-target --target-id 111122223333 --filter SERVICE_CONTROL_POLICY
     aws organizations describe-policy --policy-id <policy-id>
     ```
   - **Fix:** sign in with an exempted permission set, or have the Organizations admin re-run
     `bedrock-admin block apply --account 111122223333 --method scp --admin-permission-set <your-set>`
     (repeatable). If your organization manages the SCP by hand or with Terraform, make sure its
     `ArnNotLike` condition exempts a permission set that is actually assigned to the account.

2. **An AWS Budgets AI cost block SCP (tagged `budgets:managed`).**
   - **Symptom:** every Bedrock model call in the account is denied — both admins and users
     (`bedrock doctor` fails too) — even though no user is paused in `bedrock-admin usage`.
   - **Cause:** an account-level AWS Budgets AI cost block SCP configured from the Organizations
     management account outside `bedrock-admin` (visible to the Organizations admin via the same
     `list-policies-for-target` / `describe-policy` commands above).
   - **Resolution:** `bedrock-admin unpause` cannot lift it. The block lifts automatically at the
     start of the next budget period, or earlier if the Organizations admin raises the budget
     amount in the management account.

## 10. Turn on web search (optional)

```yaml
# bedrock.yaml
web_search:
  enabled: true
  exclude_domains: [example.com]   # optional, up to 100
```

```bash
bedrock-admin apply
```

Claude Code's built-in web search doesn't work on Bedrock. With `web_search.enabled`, Step 1.8
creates an AgentCore gateway with the AWS Web Search tool, and each personal role may call it.
Users then run `bedrock claude`, which tests one search and prints the MCP server to add to Claude
Code and the desktop app ([user guide](user-guide.md#web-search)).

<details>
<summary>Cost, regions and what apply changes</summary>

- Web Search costs $7 per 1,000 searches; the gateway itself is free. This cost is not managed
  here: the setup manages only Bedrock model spend. Billing records no caller on search rows, so
  searches don't count against personal budgets and nothing limits them.
- The gateway is in the file's `region`, which must be `us-east-1`, `eu-west-1` or `ap-northeast-1`.
  Users whose profile is in another region still use it: `bedrock claude` finds the gateway and
  prints its region.
- `plan` shows Step 1.8 (role, gateway, target) and a `~` on each personal role: `bedrock-invoke`
  gains the right to call the gateway. Paused users can't search: `bedrock-deny-<id>` denies it too.
- Searches show in `usage` under untracked spend as `web search (AgentCore)`, one line for the
  whole account.
- Setting `enabled: false` and running `apply` removes the gateway, its target and the role, and
  takes the right back from the personal roles. `uninstall` removes them too.
- `exclude_domains` are lowercase domain names; results from them are never returned. Changing the
  list updates the target in place.
- `doctor` shows the gateway and target status and the connector version.
- Users' searches go to AWS only. AWS's Web Search terms ask that results shown to people keep their
  source links; Claude Code shows them by default.

</details>

## 11. Remove everything

```bash
# set users: [] in bedrock.yaml, then
bedrock-admin apply --yes
bedrock-admin uninstall          # add --delete-data to also delete the cost export bucket
```

<details>
<summary>Details</summary>

`uninstall` removes this id's schedules, Lambda, roles, `bedrock-deny-<id>`, web search gateway and
cost export, and sends a last central report marked `uninstalled` when `report:` is set. Other setups in the account are left alone; a cost export and bucket they [share](#more-than-five-setups-in-one-account) are kept for them. It asks first; without a terminal it needs `--yes`.

It refuses while personal roles remain:

```text
$ bedrock-admin uninstall
error: 3 personal roles remain (bedrock-user-acmeprod-achen, bedrock-user-acmeprod-bkim, bedrock-user-acmeprod-cdiaz); offboard them first (users: [] then bedrock-admin apply --yes)
```

Offboard everyone first: set `users: []`, then `bedrock-admin apply --yes`. `uninstall --dry-run`
prints what it would remove and changes nothing.

It keeps the cost export bucket, with the billing history and the snapshots. Add `--delete-data`
to delete it too. Do that only if you won't set up again soon: S3 bucket names are global, so after
deleting, S3 may hold the name for a while (`apply` then fails with `OperationAborted`), and another
AWS account could claim it. In a terminal, `uninstall` asks again before deleting the bucket;
`--yes --delete-data` deletes it without asking.

</details>

## The `id`: several setups in one account

Each `bedrock.yaml` is one setup, named by its `id`. Every name `apply` creates
ends in the id, and everything is tagged `bedrock-admin:id` with it (schedules can't be tagged, so
the id is in the schedule's description). So several setups can share one AWS account, each with its
own users, budgets, `models:`, pause policy, monthly Lambda, cost export and bucket (a new setup can
[share another's cost export](#more-than-five-setups-in-one-account)).

Several teams don't need several setups. If one admin runs them all and they can share `models:`
and the pause policy, keep one setup and give each team's users their own `product:`: spend is
then split by team in billing (once `product` is a cost allocation tag) while users, limits and
`usage` stay in one file. Use a setup per team when teams have their own admins, models or
settings.

```yaml
product: genai-tools            # default for everyone
users:
  - email: achen@example.com
  - email: cdiaz@example.com
    product: data-platform      # charged to the data platform team
```

| Resource | Name |
| --- | --- |
| Personal role | `bedrock-user-<id>-<name>`, path `/bedrock-users/<id>/` |
| Budget | `bedrock-<id>-<name>` |
| Pause policy | `bedrock-deny-<id>` |
| Pause SNS topic | `bedrock-pause-<id>` |
| Monthly Lambda, its role and schedule | `bedrock-monthly-unpause-<id>` |
| Daily schedule | `bedrock-daily-<id>` |
| Users' daily usage files | `s3://<bucket>/bedrock-admin/usage/<id>/<role>/YYYY-MM.json` |
| Scheduler role | `bedrock-monthly-unpause-scheduler-<id>` |
| IAM user policy | `bedrock-iam-users-<id>`, path `/bedrock/` |
| Web search gateway and its role | `bedrock-web-search-<id>`, `bedrock-web-search-gateway-<id>` |
| Cost export and bucket | `bedrock-cur-<id>`, `bedrock-cur-<account>-<id>` |

One person can be a user of several setups; they get a role in each. `apply`, offboarding,
`uninstall` and the monthly Lambda only touch their own id, so you can't offboard someone by accident
from another setup's file.

- A resource with the setup's name but no id tag, or another id's tag, is a conflict (`!`), for
  example "exists without a bedrock-admin:id tag (made outside bedrock-admin); remove it, then
  apply". It is left alone.
- A personal role of the id without the tag is listed under Users as `not managed (...)` and left
  alone.
- `usage` counts spend through other setups' personal roles neither as tracked nor untracked; it
  prints it as one line, "Other setups in this account".
- Shared by every setup in the account: the cost allocation tag (Step 1.6) and the
  [block](#9-block-direct-model-calls) on direct model calls.
- Users run `bedrock setup --id <id>`; `apply` prints that command. Someone in two setups runs `bedrock setup` once per setup, and adds
  `--profile-name <name>` to the second so it doesn't replace the first `bedrock` profile, for
  example `bedrock setup --id longhorn --profile-name bedrock-longhorn`. `bedrock doctor`, `claude`
  and `usage` take the same `--profile-name`.

### Choosing an id

Users type the id once, in `bedrock setup --id <id>`, and see it in their role's name. It can't be
renamed. So pick:

- the name of the team or product the users belong to, such as `rancher` or `harvester`: users
  recognize it, and a typo is easy to spot;
- something that lasts: not a person, a quarter, or a state such as `test` or `new`;
- a name unique in the account. Other accounts may use the same id; fleet reports tell them apart by
  account.

It may use lowercase letters and digits with single `-` or `_` separators, starting and ending with
a letter or digit, with 1–20 letters and digits once separators are stripped. AWS names, paths,
tags and S3 keys use the stripped form (`rancher-qa` deploys as `rancherqa`, which is what the AWS
console shows); `bedrock-admin`, fleet reports and the web app show your spelling, and flags and
web filters accept either. Ids that strip to the same form (`rancher-qa`, `rancher_qa`) are the same
setup, so changing only the separators renames nothing in AWS. If a user mistypes the id,
`bedrock setup` finds no role and stops without changing their profile.

### List, change or remove a setup

`bedrock-admin setups` lists every setup in the profile's account, whatever its id. It needs no
file; with `-f`, the profile's account must be the file's, and the file's id is marked `*`:

```text
Setups in account 111122223333 (profile bedrock-admin)

ID        PRODUCT   USERS  PAUSED  LAST USED   SPEND (USD)  BUDGET (USD)
bedrock   bedrock   5      0       never       0.00         500.00        idle
team1 *   rancher   12     1       2026-10-31  210.40       1200.00
```

A setup is `idle` when none of its personal roles has been used for 30 days and it is older than
that; `plan` also prints a `Note:` for other idle setups in the account. `read by <ids>` marks a
setup whose cost export [other setups share](#more-than-five-setups-in-one-account).

An id can't be renamed: a new `id:` is a new setup next to the old one, and `apply` never touches
the old one. Until the old setup is removed, both report to `fleet report`, and the old one keeps
the users' spend while they still use its roles. To move to a new id:

1. Set `id:` to the new id and `apply`. Send the users their commands again
   (`bedrock-admin users --commands`): each runs `bedrock setup --id <new> --yes`.
2. Once they have, remove the old setup:

   ```sh
   bedrock-admin move --from <old>        # add --dry-run to see what it removes
   ```

`move` offboards every user of the old id and uninstalls the old setup. Users who haven't run their
new setup command yet lose access until they do; users of the old id who aren't in your file lose it
for good, and `move` names them before it asks. It refuses until the new setup is applied, keeps the
old cost export bucket unless you pass `--delete-data`, and refuses `--delete-data` when the new
setup writes to the same bucket. Its last central report is marked `moved`, so `fleet report` shows
the old setup as `moved to <new>` until the month ends, and leaves it out of the totals; its months
stay in the usage views.

### More than five setups in one account

AWS allows five cost exports per account. When a new setup would need a sixth, `plan` shows a
conflict on its cost export and `apply` changes nothing. The conflict names the setups whose export
it can read, those in its own region first:

```text
! 1.1 cost export bedrock-cur-team6  the account already has 5 cost exports, the most AWS allows; read another setup's instead: set cost_export.shared_with: team1 in the file (setups with an export: team1 (us-east-1), team2 (us-east-1), eu (eu-central-1))
```

First consider one setup with a `product:` per team (above). Otherwise, let the new setup read an
existing setup's cost export instead of making its own:

```yaml
id: team6
cost_export:
  shared_with: team1    # reads bedrock-cur-team1 in bedrock-cur-<account>-team1
```

- **Set up `team1` first.** If it set `cost_export.name`, `bucket` or `prefix`, set the same values.
  `apply` doesn't create or change the export or bucket; `plan` shows them as `shared with team1`.
- **Each setup keeps its own files**: `team6` writes its snapshots to `bedrock-admin/snapshots-team6`
  (or its `snapshot_prefix`) and usage files under `bedrock-admin/usage/team6/`.
- **Central reporting is per setup.** Sharing `team1`'s cost export doesn't share its central
  report: each setup reports itself to `<account>/<id>.json` only when its own `bedrock.yaml` has a
  `report:` section.
- **Any region works.** The export covers the whole account, so `team6` can read `team1`'s even when
  their regions differ. Its snapshots and usage files are then stored in `team1`'s bucket region,
  which matters if a team's data must stay in a region, and its daily run reads across regions
  (some S3 data transfer). Prefer an owner in the same region when there is one.
- **Readers are listed** by `bedrock-admin setups` (`read by team6, …`) and on the owner's page in
  the fleet web app. While others read it, `team1` can't rename the export or move it to another
  bucket (`plan` shows a conflict naming them).
- **Removing the owner hands it over.** Uninstalling or moving `team1` keeps the export and bucket
  (even with `--delete-data`) and tags them to the first remaining reader. Its `plan` then shows
  `owned (handed over from team1)`, and it acts as the owner even while its file still says
  `shared_with: team1`. If the readers changed since `plan`, that step aborts and asks you to run it
  again; nothing is deleted. An export left with no owner shows in a reader's `plan` as an update
  that claims it.
- **Removing a reader** keeps the export and bucket; `--delete-data` deletes only that reader's
  snapshots and usage files.
- **New setups only.** `plan` refuses `shared_with` for an id that already has its own export. To
  free an export, set up a new id with `shared_with` and `move` the old one to it
  ([List, change or remove a setup](#list-change-or-remove-a-setup)).
- **Every admin of the owner and its readers needs v2.0.0 or later** of `bedrock-admin`: an older
  one doesn't know `shared_with` and would delete the owner's export on `uninstall` or `move`. A
  reader's `plan` warns when the owner was last applied with an older version, or when it can't
  tell (the owner's next `apply` records its version).

How readers are detected and handed over:
[design](design.md#10-the-id-several-setups-in-one-account).

## Several accounts

Each AWS account has its own `bedrock.yaml`, for example `bedrock-longhorn.yaml` and
`bedrock-harvester.yaml`. Each file has its own `account` and `profile`, so pass the file to every
command:

```sh
bedrock-admin plan  -f bedrock-harvester.yaml
bedrock-admin apply -f bedrock-harvester.yaml
bedrock-admin usage -f bedrock-harvester.yaml
```

(or `export BEDROCK_ADMIN_CONFIG=bedrock-harvester.yaml`). Nothing is shared between accounts: each
has its own users, budgets, monthly Lambda, web search gateway and cost export, and each needs its
own Step 1.6 and `block apply` from your org admin.

The same person can be a user in several accounts; they get a role in each. `bedrock setup` takes
the account from the SSO profile it signs in with, so they need an SSO profile for each account
(configure one SSO profile per account, with any role they have there). The messages you send differ
per account:

- First account: `bedrock setup --id <id> --source-profile <SSO profile for account A>`. It writes
  the `bedrock` profile.
- Second account: `bedrock setup --id <id> --source-profile <SSO profile for account B> --profile-name
  bedrock-<product>`, for example `--profile-name bedrock-harvester`, so it doesn't replace the
  first one.

`apply` prints only `bedrock setup` with `--id` (or `--role-arn`) and, when needed, `--region`; add
`--source-profile` and `--profile-name` yourself for someone already in another account. They then use
`bedrock doctor --profile-name bedrock-harvester`, and the same flag for `claude` and `usage`, or
`AWS_PROFILE=bedrock-harvester` for Claude Code and other tools.

## Central reporting (optional)

If your organization has a central admin who follows several teams' setups, they give you a
`report:` section. It's off unless `bedrock.yaml` has one. Add it (or pass `--report-bucket` and
`--report-region` to `configure`), then run `apply`:

```yaml
report:
  bucket: bedrock-reports-999999999999
  region: us-east-1        # the bucket's region
  # include_emails: false  # send counts only, no user's email
```

The setup then sends a short report:

- on every `apply`, daily at 07:00 UTC from the monthly Lambda (schedule `bedrock-daily-<id>`),
  once more on `uninstall` (marked `uninstalled`) and on `move` (marked `moved`);
- to `s3://<bucket>/<account>/<id>.json`: the setup's settings (id, region, `bedrock-admin` version,
  `product:`, default limit, pause and alert percentages, `models:`, the version's `baseline_models`,
  web search on or off), counts of onboarded, set up and paused users, this month's spend from the
  budgets (also split by product), and a read-only `config` YAML snapshot of the effective
  `bedrock.yaml` last applied (stored in `<snapshot_prefix>/config.json` in the setup's own
  cost-export bucket so the daily Lambda carries it forward without growing its 4 KB environment
  variables; visible only to global fleet admins in the web app);
- with each onboarded user's email, kind, product, set up, paused, limit and any per-user overrides
  (`pause_at_percent`, `alert_at_percent`, `notify` when they differ from `defaults:`), plus the
  recent callers who ran `apply`, `move` or `uninstall` (`applied_by`: STS session name — email for
  SSO — or IAM user name, role/user ARN, time and version, up to 5; informational only, visible only
  to fleet global and group admins), so those emails leave the account. Set `include_emails: false`
  and `apply` to send counts only (which also omits `applied_by` and redacts emails in the `config`
  YAML snapshot). `apply` says which it sent: `Sent the central report to s3://… (with each user's
  email; set include_emails: false under report: to send counts only).`

The daily run also sends the setup's daily usage to `s3://<bucket>/<account>/<id>/usage/YYYY-MM.json`
(per day and product, active users and tracked spend, and each user's spend unless
`include_emails: false`), for the fleet web app's My usage page.

A failed report is only a warning. Your setup can write only its own account's reports. Remove
`report:` and `apply` to stop; the daily schedule stays for the users' own usage files.

Upgrading from a release where an unset `include_emails` meant counts only: `plan` shows `update
the central report settings: now with users' emails`, and `apply` turns emails on unless the file
says `include_emails: false`.

### Your own usage, and a fleet view

Your setup can write its reports to the bucket but not read them back: the bucket is the central
admin's. For your own setup's users and spend, use `bedrock-admin usage`; it reads your setup's own
cost export (see [7. Read spend](#7-read-spend)). `bedrock-fleet report --bucket <bucket>` with your profile
fails with `may not read s3://<bucket>`.

If you want the fleet views (`--by product`, `--by day`, `--by month`) of your account's setups, or
follow several teams' setups, ask the central admin to make a group of them; a group can be one
whole account (`bedrock-fleet group add <name> --member <your account>`). See
[For a group's admin](central-admin-guide.md#for-a-groups-admin).

For the [fleet web app](fleet-web-guide.md#which-web-login-command)'s view of your team's setup
only (its users and spend, with no group pages), run `bedrock-admin web login <url>` in the setup's
directory, where `bedrock.yaml` is (or pass `-f <path>`). No extra configuration is needed after
your first `bedrock-admin apply` with this version: `apply` records your IAM role in the setup's
report so you can sign in to that setup automatically. Single-setup mappings
(`bedrock-fleet account set <account>/<id>`), fleet groups covering the setup, and global admin
roles also work. For a whole-account, group, or fleet view (including central default account roles),
use `bedrock-fleet web login <url>`. Narrowing to one setup is a view filter, not a security
boundary, when several teams share one role. Your Bedrock users can see their own spend there too,
with `bedrock web login <url>`.

The central admin's side (`bedrock-fleet`) is in the
[central admin guide](central-admin-guide.md).

### Troubleshooting central reporting

If your setup is missing or stale in `bedrock-fleet report` or the fleet web app, check your own
setup first with `bedrock-admin doctor`, then check the central side with the central admin.

#### Setup admin checks

Run `bedrock-admin doctor` (read-only). When `report:` is not set in `bedrock.yaml`, it prints one
`ok` line (`central report: off …`) noting that the fleet view won't show this setup (and, when
`cost_export.shared_with` is set, that sharing a cost export doesn't share its central report), with
the `configure` and `apply` commands to turn it on. When `report:` is configured, it runs four
checks:

- **`central report config`**: verifies `report.bucket` and `report.region` are set in
  `bedrock.yaml`.
- **`central report lambda`**: verifies `bedrock-monthly-unpause-<id>` is deployed with a
  `REPORT_SETUP` matching `report.bucket` and `report.region`, and that `bedrock-daily-<id>` is
  `ENABLED` and targets it.
- **`central report role`**: reads the Lambda role's inline policy (`bedrock-monthly-unpause`) and
  verifies it allows `s3:PutObject` on `arn:aws:s3:::<bucket>/<account>/*`.
- **`central report upload`**: scans the newest streams in
  `/aws/lambda/bedrock-monthly-unpause-<id>` (last 7 days) for the latest upload
  (`sent s3://<bucket>/<account>/<id>.json`) or error.

Two things are normal and not failures:

- **Write-only bucket**: your setup can write to `s3://<bucket>/<account>/*` but cannot read or
  list the central bucket. `may not read s3://<bucket>` (for example from `bedrock-fleet report`) is
  expected.
- **Skipped checks (`WARN`)**: `doctor` uses only read permissions your caller already has. Missing
  `lambda:GetFunction`, `scheduler:GetSchedule`, `iam:GetRolePolicy`, or `logs:FilterLogEvents`
  shows as a `WARN` (`skipped: missing …`) instead of `FAIL`.

Manual fallbacks when `doctor` skips checks or you want to test immediately:

- Read the daily Lambda's CloudWatch Logs in the setup's region:

  ```bash
  aws logs tail /aws/lambda/bedrock-monthly-unpause-<id> --region <region> --since 7d
  ```

  Look for `sent s3://<bucket>/<account>/<id>.json` (success) or errors such as `AccessDenied`,
  `NoSuchBucket`, `PermanentRedirect`, or `Status: error`.
- Run `bedrock-admin apply` to send `<account>/<id>.json` immediately with your admin credentials
  (look for `Sent the central report to s3://…`), or invoke the daily Lambda once to test the
  Lambda's own role and refresh `<account>/<id>/usage/YYYY-MM.json` without waiting for 07:00 UTC
  (see [A daily run that fails](#a-daily-run-that-fails)):

  ```bash
  aws lambda invoke --function-name bedrock-monthly-unpause-<id> --region <region> \
    --cli-binary-format raw-in-base64-out --payload '{"action":"daily"}' /dev/stdout
  ```

#### Central admin checks

When a setup's own checks pass (or its Lambda logs `AccessDenied`), check the central side:

- **Bucket policy**: the bucket allows `s3:PutObject` to `<bucket>/${aws:PrincipalAccount}/*` only
  for accounts in the configured AWS Organization (`bedrock-fleet init`) or the explicit
  `--accounts` list. If the account isn't in the org or list, run
  `bedrock-fleet init --accounts <full comma-separated list>` (or `bedrock-fleet init` to repair
  policy drift).
- **Object prefix**: reports must land under `<account>/<id>.json` and daily usage under
  `<account>/<id>/usage/YYYY-MM.json`. Writes outside the caller's `<account>/` prefix are denied.
- **Timing**: `bedrock-admin apply` uploads `<account>/<id>.json` immediately, while daily refreshes
  and usage files arrive after the **07:00 UTC** daily run and then the web app's next sync.
- **Fleet web app ingest (`/healthz`)**: check `status` (`ok` vs `degraded`), `data_as_of`,
  `ingest.mode` (`pull` polls every 5 minutes; `queue` updates within seconds via
  `bedrock-fleet init --events` plus an hourly full re-read), `ingest.last_sync`, and
  `ingest.fallback` (`true` means the SQS queue couldn't be read and the app fell back to pulling).

#### Common symptoms

| Symptom | Cause | Fix |
| --- | --- | --- |
| `central report: off` (`ok`) | No `report:` section in `bedrock.yaml` (sharing another setup's cost export via `cost_export.shared_with` doesn't share its central report) | Run `bedrock-admin configure -f <file> --report-bucket <bucket> --report-region <region>`, then `bedrock-admin apply` |
| `central report config` `FAIL` | `report.bucket` or `report.region` missing in `bedrock.yaml` | Set both under `report:` in `bedrock.yaml` and run `bedrock-admin apply` |
| `central report lambda` `FAIL` | Lambda not deployed, deployed with an older CLI (no `REPORT_SETUP`), wrong bucket/region, or `bedrock-daily-<id>` missing/disabled | Run `bedrock-admin apply` with the current CLI |
| `central report role` `FAIL` | Lambda role inline policy doesn't allow `s3:PutObject` on `arn:aws:s3:::<bucket>/<account>/*` | Run `bedrock-admin apply` to update the Lambda role policy |
| `central report upload` `WARN` ("no log group" / "no daily report run found") | New setup or no daily run in the last 7 days | Wait for the 07:00 UTC daily run, run `bedrock-admin apply`, or invoke the daily Lambda once |
| `central report upload` `WARN` ("last upload is over 48h old") | Daily Lambda stopped running or failed silently | Check `bedrock-daily-<id>` and `/aws/lambda/bedrock-monthly-unpause-<id>` in CloudWatch Logs |
| `central report upload` `FAIL` with `AccessDenied` | Reporting account isn't allowed by the central bucket policy, or the Lambda role policy is stale | Central admin checks the AWS Org or runs `bedrock-fleet init --accounts …`; setup admin runs `bedrock-admin apply` |
| `central report upload` `FAIL` with `NoSuchBucket` | `report.bucket` is misspelled or deleted | Fix `report.bucket` in `bedrock.yaml` and run `bedrock-admin apply` |
| `central report upload` `FAIL` with `PermanentRedirect` / `AuthorizationHeaderMalformed` / wrong region | `report.region` doesn't match the central bucket's actual region | Fix `report.region` in `bedrock.yaml` and run `bedrock-admin apply` |
| `doctor` prints `WARN` (`skipped: missing …`) | Caller lacks read permission (`lambda:GetFunction`, `scheduler:GetSchedule`, `iam:GetRolePolicy`, or `logs:FilterLogEvents`) | Grant the missing read permission or inspect the resource/logs manually with the AWS CLI |
| `may not read s3://<bucket>` from the setup account | Expected: setup accounts only have write (`s3:PutObject`) access to their own `<account>/*` prefix | Use `bedrock-admin doctor` and `bedrock-admin usage` locally; read central reports from the central account or fleet web app |
| Report is in S3 under `<account>/<id>.json` but missing or stale in the fleet web app | Waiting for the next sync, SQS queue fallback, or degraded ingest | Wait up to 5 minutes (`pull`) or check `/healthz` (`status`, `data_as_of`, `ingest.mode`, `ingest.last_sync`, `ingest.fallback`) and app logs |

## Emails

Only AWS Budgets sends email, from `budgets@costalerts.amazonaws.com`, with fixed wording:

| Email | Sent to |
| --- | --- |
| Alert at each `alert_at_percent` | The user's `notify` address and any `additional_notify_emails` |
| Paused at `pause_at_percent` | The user's `notify` address and any `additional_notify_emails` |

No email is sent for a pause or unpause by hand, an unpause by `apply`, or a monthly report.

## Things to know

- The pause is a soft limit. AWS Budgets updates spend about three times a day, so the pause comes
  3 to 16 hours after someone crosses the trigger, and they can go somewhat over.
- After a limit raise unpauses someone, more spend can still arrive. If it passes the new trigger,
  they are paused again, which is intended.
- A pause takes effect within seconds of the policy change, including in running sessions.
- Personal role credentials last one hour and are refreshed automatically. A session lasts as long
  as the user's sign-in: the IAM Identity Center session (8 hours by default, up to 90 days, set
  in Identity Center settings by the Organizations admin), or, with an IAM user access key, until
  the key is deactivated. Raising the role's 1-hour limit
  wouldn't help: SSO users reach the role by role chaining, which AWS caps at 1 hour.
- `--json` works on every command, for scripts.

### Upgrading to v2.1.0: no more global. baseline models

From v2.1.0 the baseline has no `global.` Claude models (they were in it before). When `models:`
lists models and doesn't list the `global.` ones, the first `plan` after the upgrade warns:

```text
  1.5 global. Claude models                    no longer baseline models
    warning: the global. Claude models are no longer baseline models (this setup was last applied with bedrock-admin v2.0.0): after this apply personal roles may call only models: and the us. and eu. baseline models. ...
```

and `apply` removes them from every personal role. Users who call a `global.anthropic.claude-*` ID
then get AccessDenied. Before you apply, choose one:

- **Keep them**: list the `global.` IDs under `models:` (for example
  `global.anthropic.claude-sonnet-5-5`). Nothing changes for users.
- **Move users to `us.`/`eu.`**: tell them to run, after your `apply`:

  ```bash
  bedrock setup --id acmeprod --region us-east-1 --yes   # only if their profile region is outside the US and EU (or an EU region)
  bedrock claude                             # prints the new settings: copy them into Claude Code
  bedrock doctor                             # tests every model they may use
  ```

  `bedrock claude` prints the region's `us.` or `eu.` model IDs; users replace the `global.` IDs
  in their Claude Code settings (`ANTHROPIC_MODEL`, `ANTHROPIC_DEFAULT_*_MODEL`) and Claude desktop
  app model list with them.

With an empty `models:` nothing changes: personal roles may still call any Claude model, `global.`
ones included. The warning shows until the setup is applied by v2.1.0 or later.

### A daily run that fails

The Lambda `bedrock-monthly-unpause-<id>` runs the daily usage at 07:00 UTC and the monthly re-arm
at 06:00 UTC on the 1st. `bedrock-admin doctor` checks its resources, not its runs, so it can be all
green while every run fails. When the central report says **daily run stopped**, or a user's
`bedrock usage` warns that the daily run may have stopped (its file is over 2 days old), read the errors in the CloudWatch log group
`/aws/lambda/bedrock-monthly-unpause-<id>` (in the setup's region): a `REPORT` line with
`Status: error`, `Runtime.OutOfMemory` or `Status: timeout` is a failed run. AWS retries a failed
run twice, so one failed attempt followed by a good one is fine. A good run logs, per month,
`<n> rows scanned, <n> lines kept`, then `peak memory <n> MB of 1024 MB`.

Up to 1.6.0, the daily run read every row of the cost export into memory, and an account with a
lot of non-Bedrock spend could make it run out of its 1 GB (`Runtime.OutOfMemory`, then timeouts),
from the day its export's first big file landed. To recover after upgrading:

1. `bedrock-admin apply` with the new release: it updates the Lambda's code.
2. Run the daily run once rather than wait for 07:00 UTC:

   ```sh
   aws lambda invoke --function-name bedrock-monthly-unpause-<id> --region <region> \
     --cli-binary-format raw-in-base64-out --payload '{"action":"daily"}' /dev/stdout
   ```

   It rewrites this month's usage files (and on the 1st or 2nd, last month's too) and, with
   central reporting on, the setup's report; running it again only rewrites them, so it's safe to
   repeat. Spend from the missed days is back too: it comes from the export, not from the runs.

The monthly re-arm on the 1st doesn't read the export, so it wasn't affected. If its log shows it
failed on every try, run it the same way with `--payload '{}'`, but only on the 1st (UTC): it saves
last month's snapshot from the budgets as they are now and re-arms every paused budget (keeping
pauses by hand). Repeated on the 1st, it changes nothing more; later in the month it would unpause
people paused this month and overwrite last month's snapshot.

## Run the tests

The end-to-end tests run the real binaries against a real AWS account, by hand, in a container. See
[tests/e2e/README.md](tests/e2e/README.md). The unit tests run with `go test ./...`; see
[CONTRIBUTING.md](CONTRIBUTING.md#development).

## Cheat sheet

| I want to | Run |
| --- | --- |
| Create my SSO profile | `bedrock-admin configure sso` |
| Write the settings | `bedrock-admin configure` |
| See what would change | `bedrock-admin plan` |
| Make it so | `bedrock-admin apply` (`--yes` to remove users, `--no-delete` to skip removals) |
| Add, remove or change a user | Edit `bedrock.yaml`, then `plan` and `apply` |
| Unblock a paused user and keep a cap | Raise `limit_usd` or `pause_at_percent`, then `apply` |
| Unblock a paused user for the month | `bedrock-admin unpause <email> --reason "..."` |
| Block a user now | `bedrock-admin pause <email> --reason "..."` |
| See my setup's spend | `bedrock-admin usage` |
| See who has set up | `bedrock-admin users` |
| Send a user their commands again | `bedrock-admin users --commands` |
| List the setups (ids) in the account | `bedrock-admin setups` |
| Report to a central bucket | Add `report:` to `bedrock.yaml`, then `apply` |
| A fleet view of my account's setups | Ask the central admin for a group, then `bedrock-fleet group use <access point ARN>` it gives you |
| Capture an account in a file | `bedrock-admin export > bedrock.yaml` |
| Check my setup | `bedrock-admin doctor` |
| Stop direct model calls | `bedrock-admin block policy`, send the file to your org admin; then `bedrock-admin block status` |
| Set up past five setups in an account | `cost_export: {shared_with: <id>}` in the new file (`plan` names the setups to pick from), then `apply` |
| Move users to a new id | New `id:`, `apply`, users rerun `bedrock setup --id <new> --yes`, then `bedrock-admin move --from <old>` |
| Remove everything | `users: []`, `bedrock-admin apply --yes`, then `bedrock-admin uninstall` |
| Set up a user's machine | The commands `apply` printed (the user runs them) |
