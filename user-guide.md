# Amazon Bedrock: user guide

For anyone who uses Claude through Amazon Bedrock, for example in Claude Code. Setup takes a few
minutes.

> Before you begin, your admin must have set up the AWS account and onboarded you. They send you
> the command to run, such as `bedrock setup --id rancher`. Until you are onboarded, setup stops with
> `you can't use <role>` and leaves your AWS config unchanged.

## Contents

- [Quick start](#quick-start)
- [How it works](#how-it-works)
- [Why use your personal role](#why-use-your-personal-role)
- [Commands](#commands)
- [Before you start](#before-you-start)
- [Setup](#setup)
  - [Step 1. Create your sign-in profile](#step-1-create-your-sign-in-profile)
  - [Sign in with an IAM user access key](#sign-in-with-an-iam-user-access-key)
  - [Step 2. Write your Bedrock profile](#step-2-write-your-bedrock-profile)
  - [Step 3. Check it](#step-3-check-it)
  - [Step 4. Set up Claude Code](#step-4-set-up-claude-code)
  - [How long a session lasts](#how-long-a-session-lasts)
  - [Running an agent for hours or days](#running-an-agent-for-hours-or-days)
  - [Web search](#web-search)
  - [Codex](#codex)
- [Check your spend](#check-your-spend)
  - [On the web](#on-the-web)
- [Which models you may use](#which-models-you-may-use)
- [If something goes wrong](#if-something-goes-wrong)
- [When you're paused](#when-youre-paused)

## Quick start

```bash
bedrock configure sso ... && bedrock setup --id <id>   # the full line your admin sent you
bedrock claude                # test Claude Code, print the settings to add
```

Then add the printed settings to Claude Code or the Claude desktop app. When your SSO session
expires, `bedrock login` signs you in again. Folded sections below hold sample output and details.

## How it works

- You call Bedrock through a personal AWS role that only you can use, from your SSO login (or an
  IAM user's access key, if your admin gave you one).
- You may use Anthropic Claude models except the Fable family, OpenAI models, and Amazon Ergo 1.0,
  Moonshot AI Kimi K3.1, xAI Grok 4.7, Z.AI GLM 5.3 and Z.AI GLM 5.4 (with the Bedrock API). Your
  admin may allow only some, but the built-in models are always allowed: Claude Opus, Sonnet and
  Haiku 5.5 (`us.` or `eu.`), and in the US the baseline OpenAI and partner profiles.
  `bedrock models` lists yours.
- Use a US or EU region for the built-in models; other regions only work with models your admin
  explicitly allows (such as `global.` profiles).
- You have a monthly budget. AWS Budgets emails you at the alert threshold (usually 80%). At the
  limit, your access is paused until your admin unpauses you or the 1st of next month.

## Why use your personal role

Calls through your personal role (the `bedrock` profile) count toward your budget and are capped.
Calls from any other profile still show your email in the admin's report, but have no budget, no
alert and no cap, and may be blocked.

<details>
<summary>Personal role compared with other profiles</summary>

You can call Bedrock from another profile, such as an `AWSAdministratorAccess` SSO login, but
please don't:

| | Personal role (`bedrock` profile) | Any other profile |
| --- | --- | --- |
| Who made the call | Your email | Your email (found later in a report) |
| Counts toward your budget | Yes | No |
| Alert email before the limit | Yes | No |
| Pause at the limit | Yes | No, so there is no limit at all |
| Cost charged to your team or product | Yes | No, it shows as untracked spend |
| What a coding agent such as Claude Code can do in AWS | Only call Claude models | Everything that profile allows |

Your admin may also block model calls from other SSO profiles, leaving the personal role the only
way in.

</details>

## Commands

| Command | What it does | Section |
| --- | --- | --- |
| `bedrock configure` | Creates the profile you sign in with, once: `configure sso` an SSO profile, like `aws configure sso`; `configure access-key` your IAM user's access key | [Step 1](#step-1-create-your-sign-in-profile) |
| `bedrock login` | Signs in again to your SSO profile in the browser, like `aws sso login` | [Step 1](#step-1-create-your-sign-in-profile) |
| `bedrock whoami` | Shows the account and identity a profile signs in as | [Step 1](#step-1-create-your-sign-in-profile) |
| `bedrock setup` | Writes the `bedrock` profile for your personal role in `~/.aws/config`, then runs `doctor` | [Step 2](#step-2-write-your-bedrock-profile) |
| `bedrock doctor` | Checks your sign-in (SSO or IAM user access key), the `bedrock` profile, your personal role and test calls to the built-in models | [Step 3](#step-3-check-it), [If something goes wrong](#if-something-goes-wrong) |
| `bedrock claude` | Tests Claude Code with the `bedrock` profile and prints the settings to use. Changes no Claude settings | [Step 4](#step-4-set-up-claude-code) |
| `bedrock usage` | Shows this month's spend against your budget, where you get paused, whether you are paused, and your spend per day and per model | [Check your spend](#check-your-spend) |
| `bedrock web` | `web login` signs you in to your organization's fleet web app with your personal role, and opens My usage in the browser | [On the web](#on-the-web) |
| `bedrock models` | Lists the models you may use in your profile's region | [Which models you may use](#which-models-you-may-use) |

Exit codes: 0 ok, 1 error, 2 a check failed. Run `bedrock <command> --help` for the flags.

## Before you start

- You can sign in to the AWS account with SSO, or your admin gave you an IAM user's access key
  ([Sign in with an IAM user access key](#sign-in-with-an-iam-user-access-key)).
- The `bedrock` CLI is installed (other ways: [README](README.md#install)). You don't need the AWS CLI.

  ```bash
  curl -fsSL https://raw.githubusercontent.com/SUSE/bedrock-toolkit/main/install.sh | sh -s -- bedrock
  ```
- Your admin onboarded you with your SSO username: the email you sign in with, not an alias. If
  you're not sure which it is, sign in ([Step 1](#step-1-create-your-sign-in-profile)) and send your
  admin the address after `SSO user`:

  ```bash
  bedrock whoami --profile <your-sso-profile>
  ```

  ```
  Profile:  bedrock-sso
  Account:  111122223333
  Identity: SSO user achen@example.com, permission set Developer
  ARN:      arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_Developer_abc123/achen@example.com
  ```
- If your SSO email doesn't receive mail, give your admin a real mailbox for the budget emails.

## Setup

### Step 1. Create your sign-in profile

Run the `bedrock configure sso ...` part of the line your admin sent you, once:

```bash
bedrock configure sso --start-url https://example.awsapps.com/start --sso-region us-east-1 --account 111122223333 --role Developer --region us-west-2
```

- It opens your browser on the SSO sign-in page with the code filled in; approve it there. Over SSH
  or with `--no-browser`, open the printed URL anywhere and enter the code.
- Without `--account` or `--role`, it lists the accounts and permission sets you may use and asks
  (or takes the only one). On a terminal it also asks for a missing start URL or SSO region.
- It writes the profile `bedrock-sso` (`--profile-name` picks another) to `~/.aws/config`, keeps the
  previous file as `config.bak`, and reuses a profile with the same sign-in rather than adding one:

```ini
[profile bedrock-sso]
sso_session = example
sso_account_id = 111122223333
sso_role_name = Developer
region = us-west-2

[sso-session example]
sso_start_url = https://example.awsapps.com/start
sso_region = us-east-1
sso_registration_scopes = sso:account:access
```

You can also write these blocks yourself or use `aws configure sso`. If you already have an SSO
profile for the account, skip this step and sign in to it:

```bash
bedrock login --profile <your-sso-profile>
```

`bedrock login` is also how you sign in again when the session expires; `aws sso login` works just
as well (both use `~/.aws/sso/cache`). Without `--profile`, it picks the SSO profile behind your
`bedrock` profile, or before Step 2 the only SSO sign-in in `~/.aws/config`.

### Sign in with an IAM user access key

If your admin gave you an IAM user's access key instead of SSO, their line starts with
`bedrock configure access-key`:

```bash
bedrock configure access-key
```

```
Access key ID of your IAM user: AKIAIOSFODNN7EXAMPLE
Secret access key (not shown):

Wrote access key AKIAIOSFODNN7EXAMPLE to /home/achen/.aws/credentials as profile bedrock-key.
```

- It writes the key to `~/.aws/credentials` (or `$AWS_SHARED_CREDENTIALS_FILE`) as profile
  `bedrock-key` (`--profile-name` picks another) and keeps the previous file as `credentials.bak`.
  Without a terminal, it reads the key ID and secret as two lines from stdin. Run it again to
  replace the key. An existing key profile works too: pass it as `--source-profile`.
- The rest of the line, `bedrock setup --id <id> --source-profile bedrock-key --default-region us-east-1`,
  takes the region from `--region`, else the key profile, else `--default-region`.
- `setup` reads your email from the IAM user's `owner` tag (set by your admin's `apply`), or pass
  `--email`. The profile gets `source_profile = bedrock-key` and your email as `role_session_name`.
- The key itself can't call models; only the `bedrock` profile can. Your budget counts any Bedrock
  calls made with the key, and a pause denies the key too.
- `bedrock doctor` shows `sign-in: IAM user <name> (profile bedrock-key)` instead of `SSO sign-in`.

### Step 2. Write your Bedrock profile

Run the command your admin sent you. It always has `--id`, the id of your admin's setup:

```bash
bedrock setup --id <id>
```

It writes a `[profile bedrock]` block for your personal role in `~/.aws/config` (or
`$AWS_CONFIG_FILE`), signing in with your Step 1 profile, then runs `bedrock doctor`.

<details>
<summary>What it writes, and options</summary>

```ini
[profile bedrock]
role_arn = arn:aws:iam::111122223333:role/bedrock-users/bedrock/bedrock-user-bedrock-achen
source_profile = bedrock-sso
role_session_name = achen@example.com
region = us-west-2
```

- It reads your SSO identity for the account and your email, and derives your personal role from
  them. `role_session_name` is your exact SSO email: the role trusts only that session name.
- Before writing, it checks that you can use the role. If you can't (a mistyped `--id`, or you
  aren't onboarded yet), it stops and leaves the profile unchanged.
- `--id` is needed only the first time; later runs take it (or `--role-arn`, for a custom role
  name) from the existing profile. An id with `-` or `_` (such as `rancher-qa`) also works without
  them (`rancherqa`).
- You may be in several setups, with a role in each: use `--profile-name` to keep their profiles apart.
- The region comes from your SSO profile; `--region` picks another. Built-in models exist only in
  US and EU regions; elsewhere, only models your admin explicitly allows (such as `global.`
  profiles) work. Opt-in regions work only if enabled in the account.
- With several SSO profiles, it asks which one to use, or pass `--source-profile`.
- It keeps the previous file as `config.bak`. If a `bedrock` profile exists, it shows the old and new
  block and asks first; `--yes` replaces it without asking.

</details>

### Step 3. Check it

```bash
bedrock doctor
```

Every line should say `ok`, ending with `All checks passed.` If not, it prints the fix under the
failed check; see [If something goes wrong](#if-something-goes-wrong).

<details>
<summary>Sample output and options</summary>

```
ok    profile: bedrock in /Users/achen/.aws/config
ok    SSO sign-in: achen@example.com (profile bedrock-sso)
ok    permission-set access: may use arn:aws:iam::111122223333:role/bedrock-users/bedrock/bedrock-user-bedrock-achen
ok    personal role: arn:aws:sts::111122223333:assumed-role/bedrock-user-bedrock-achen/achen@example.com
ok    model us.anthropic.claude-opus-5-5: test call works
ok    model us.anthropic.claude-sonnet-5-5: test call works
ok    model us.anthropic.claude-haiku-5-5: test call works

All checks passed.
```

It tests every model your personal role allows that your region can call, as `bedrock models`
lists them: the models your admin listed and the built-in ones (`us.` in the US, `eu.` in the EU).
Each test call costs a fraction of a cent. `--model <id>` (repeatable) tests only those models;
`--json` prints the checks as JSON. It exits 2 when a check fails.

</details>

### Step 4. Set up Claude Code

```bash
bedrock claude
```

It makes one test call with Claude Code and prints the settings to add for Claude Code and the
Claude desktop app. It never changes your Claude settings. If your admin turned on web search, it
also prints how to add it; see [Web search](#web-search).

- Your personal role can only call Claude models. For other AWS commands, use your SSO (or access key) profile.
- Credentials renew automatically; see [How long a session lasts](#how-long-a-session-lasts). With
  an IAM user access key, there is no `awsAuthRefresh`: no sign-in to renew.
- To change the profile or region later, edit the settings or run `/setup-bedrock` again.

<details>
<summary>Sample output</summary>

```text
$ bedrock claude
Testing Claude Code with the bedrock profile (one short call; your Claude Code settings are not used)...

ok    Claude Code with us.anthropic.claude-sonnet-5-5: answered OK

Claude Code settings for the bedrock profile. bedrock doesn't write them; add them yourself:

  {
    "awsAuthRefresh": "bedrock login --profile bedrock-sso",
    "env": {
      "ANTHROPIC_DEFAULT_HAIKU_MODEL": "us.anthropic.claude-haiku-5-5",
      "ANTHROPIC_DEFAULT_OPUS_MODEL": "us.anthropic.claude-opus-5-5",
      "ANTHROPIC_DEFAULT_SONNET_MODEL": "us.anthropic.claude-sonnet-5-5",
      "ANTHROPIC_MODEL": "us.anthropic.claude-sonnet-5-5",
      "AWS_PROFILE": "bedrock",
      "AWS_REGION": "us-west-2",
      "CLAUDE_CODE_USE_BEDROCK": "1"
    }
  }

Where to put them, either way:
  - Work only: merge them into ~/.claude/settings.json. Every Claude Code session on this machine
    reads that file, so all of them then bill to your budget.
  - Next to a personal Claude account: put them in ~/.claude-work/settings.json and start Claude
    Code for work with: CLAUDE_CONFIG_DIR=~/.claude-work claude (for example as an alias in ~/.zshrc).

Or run claude, type /setup-bedrock (or /login, then 3rd-party platform, Amazon Bedrock), pick the
AWS profile bedrock and region us-west-2: the wizard writes the same env block.

Check in Claude Code with /status: it shows Amazon Bedrock and the bedrock profile.
us.anthropic.claude-opus-5-5 costs much more than Sonnet: switch to it with /model only when you need it.

Claude desktop app (Settings, Amazon Bedrock):
  AWS region:        us-west-2
  AWS profile name:  bedrock
  AWS CLI path:      /opt/homebrew/bin/aws
  Model list:        us.anthropic.claude-sonnet-5-5  (the first is the default)
                     us.anthropic.claude-opus-5-5
                     us.anthropic.claude-haiku-5-5
```

</details>

<details>
<summary>How the test works, and keeping models up to date</summary>

The test runs `claude -p` once in a temporary, empty config folder (`CLAUDE_CONFIG_DIR`) with no
tools, MCP servers, hooks or plugins, so your own Claude Code settings and login are untouched.
When it fails, it prints the fix and exits 2; the settings are printed anyway. Without `claude` on
your PATH, or with `--no-test`, it only prints the settings. `--model` picks the test model, a
Claude model only (test others with `bedrock doctor --model <id>`). Outside the US and EU, it uses
the Claude models your admin listed for your region (or `--model`). The
desktop app's AWS CLI path line appears when `aws` is on your PATH (the app may not see your shell's
PATH).

The model IDs are the standard defaults. Keeping them current is up to you: if your admin
announces other models, change the IDs in your Claude Code settings and the desktop app's model
list, and check one with `bedrock doctor --model <id>`. If you still use `global.` IDs and they stop
working, replace them with the `us.` or `eu.` IDs printed here.

</details>

### How long a session lasts

Your personal role's credentials last one hour, and the AWS CLI, the SDKs and Claude Code renew
them by themselves. What ends a session is the sign-in behind your source profile:

| You sign in with | Lasts | When it ends |
| --- | --- | --- |
| SSO (`bedrock login`) | Your organization's IAM Identity Center session length, 8 hours by default | Claude Code runs `awsAuthRefresh` (`bedrock login`) and shows a browser URL and code; or run it yourself |
| IAM user access key | Until the key is deactivated or rotated | Nothing to renew |

Only whoever runs IAM Identity Center for your organization can set a longer SSO session (up to 90
days), not your Bedrock admin. It applies to SSO profiles with an `sso_session`, as in Step 1. With
Microsoft AD or an external IdP behind Identity Center, the shorter of the two sessions applies. The
permission set's own 1–12 hour limit doesn't matter. A pause stops either kind within seconds.

### Running an agent for hours or days

An unattended agent (a long Claude Code session, a CI job, an agent on an AWS SDK) can use the
`bedrock` profile too, if:

- **It uses the profile, not exported keys.** Set `AWS_PROFILE=bedrock` and `AWS_REGION` (or the
  settings `bedrock claude` prints) so the SDK renews the one-hour credentials. Keys from
  `aws configure export-credentials` aren't renewed and stop within an hour.
- **Its sign-in outlives the run.** An [IAM user access key](#sign-in-with-an-iam-user-access-key)
  never needs renewing, so use one for runs of a day or more. With SSO the agent stops when the
  session ends (8 hours by default), as nobody answers the `awsAuthRefresh` browser prompt: run
  `bedrock login` right before you start it, or ask for a longer session.
- **It stops on a pause.** At your limit every call fails with `AccessDeniedException`. Make the
  agent stop or wait, not retry in a loop, and check `bedrock usage` before a long run.

> [!WARNING]
> Don't use Bedrock API keys for this: your budget doesn't count them, and short-term keys last at
> most 12 hours.

### Web search

Claude Code's own web search doesn't work on Bedrock. If your admin turned on web search,
`bedrock claude` also runs a test search and prints an MCP server to add; otherwise it prints no web
search section.

1. Install [uv](https://docs.astral.sh/uv/getting-started/installation/): Claude Code starts the
   server with `uvx`.
2. Run the `claude mcp add-json web-search ... --scope user` command that `bedrock claude` prints
   (`--scope user`: every project). If you use `CLAUDE_CONFIG_DIR=~/.claude-work`, put that in
   front of it.
3. Add this line to `~/.claude/CLAUDE.md` (or `~/.claude-work/CLAUDE.md`), as Claude sometimes
   fetches a guessed URL instead of searching:
   `For web searches, use the web-search MCP tool. Use WebFetch only to read specific URLs.`
4. In Claude Code, `/mcp` shows `web-search` as connected. On the first start `uvx` downloads the
   proxy, which can outlast Claude Code's wait: if it shows pending or failed, restart Claude Code
   or start it once with `MCP_TIMEOUT=60000`.

- Each search costs about $0.007, paid by the account, not your budget. A pause stops search too.
- The server is AWS's `mcp-proxy-for-aws`, signing each call with the `bedrock` profile. Searches
  stay within AWS.
- When you share search results, keep the source links: the search service's terms ask for it.
- Claude desktop app (Amazon Bedrock mode): Configure third-party inference, Connectors, Managed MCP
  servers, add a local (stdio) server with the command and arguments `bedrock claude` prints (not
  Streamable HTTP: only the local proxy signs requests). Then Sign in & test, save, and restart the app.
- `bedrock doctor` checks that you may use the gateway (free, no search) and warns when `uvx` is
  missing. `bedrock claude --no-search-test` skips the test search.

<details>
<summary>Sample output</summary>

```text
Testing web search (one search through your personal role)...
ok    web search: answered

...

Web search (enabled by your admin). Claude Code's own WebSearch tool doesn't work on Bedrock; this
MCP server searches through your personal role instead. It needs uv. Searches are paid by the
account, not counted against your monthly budget.

Add it for every project (with CLAUDE_CONFIG_DIR=~/.claude-work in front if you use that):

  claude mcp add-json web-search '{"args":["mcp-proxy-for-aws@1.7.0","https://bedrock-web-search-abc123.gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp","--service","bedrock-agentcore","--profile","bedrock","--region","us-east-1"],"command":"uvx"}' --scope user

Claude sometimes uses WebFetch on a guessed URL instead of searching. To steer it, add this line
to ~/.claude/CLAUDE.md:

  For web searches, use the web-search MCP tool. Use WebFetch only to read specific URLs.

...

Claude desktop app (Amazon Bedrock mode): Configure third-party inference, Connectors, Managed MCP
servers, Add, a local (stdio) server. Not Streamable HTTP: the gateway needs AWS-signed requests,
which only the local proxy makes.

  Name:     web-search
  Command:  /opt/homebrew/bin/uvx
  Args:     (one per line)
      mcp-proxy-for-aws@1.7.0
      https://bedrock-web-search-abc123.gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp
      --service
      bedrock-agentcore
      --profile
      bedrock
      --region
      us-east-1
  OAuth:    None; no headers
```

</details>

Web search works from any region: `bedrock claude` puts the gateway's region (your admin's) in
`--region`, even when it differs from your profile's.

### Codex

Codex CLI calls OpenAI models with the Bedrock Responses API, which your personal role may use.
Choose its `amazon-bedrock-runtime` provider in `~/.codex/config.toml`:

```toml
model_provider = "amazon-bedrock-runtime"
model = "us.openai.gpt-6.2-sol"

[model_providers.amazon-bedrock-runtime.aws]
profile = "bedrock"
region = "us-east-1"
```

- Use a `us.` or `global.` model ID that `bedrock models` allows you (`global.` only if your admin
  lists it).
- Don't use the `amazon-bedrock` provider: it calls another endpoint (`bedrock-mantle`), which your
  role may not use.
- Unset `AWS_BEARER_TOKEN_BEDROCK` if you have it: Codex prefers that Bedrock API key to your
  profile, and your role may not use it.
- `401 Unauthorized: ... on resource: ...:project/default`: your role predates this. Ask your admin
  to run `bedrock-admin apply`.

## Check your spend

```text
$ bedrock usage --days 5
Budget     bedrock-bedrock-achen, May 2026 (resets Jun 1)
Spent      $42.50 of $100.00 (42%)
Forecast   $90.00 by the end of the month
Pauses at  $100.00 (100%)
Access     active
As of      May 14 06:30 UTC, 2 h ago (AWS refreshes budgets a few times a day)

Per day (from the cost export, as of May 13 22:00 UTC, 11 h ago)
DATE         SPEND
2026-05-10  $0.00
2026-05-11  $0.00
2026-05-12  $6.00   ████████████████████████
2026-05-13  $3.00*  ████████████
2026-05-14  $0.00*
* still being billed: AWS adds spend up to a day late.

Per model this month
us.anthropic.claude-sonnet-5-5  $36.50
us.anthropic.claude-haiku-5-5    $4.00

Web search is not counted here: the account pays for it.
```

- It reads only your own budget, role and usage file, with the `bedrock` profile. `--json` prints
  it as JSON.
- The per-day part shows the last 14 days (`--days N`, up to 62), from a file your account writes
  for you daily at 07:00 UTC from its cost export.
- Both parts lag: AWS refreshes budgets a few times a day and bills up to a day late, so days marked
  `*` may still grow. `As of` and the per-day title say how old each part is.
- When AWS hasn't refreshed your budget for over 24 hours, a `Warning` line says so: your real spend
  may be closer to the pause than shown, so slow down near the limit. When your daily usage file is
  over 2 days old, a warning under the days says the daily run may have stopped. `--json` has
  `budget_stale`, `usage_updated_at` and `usage_stale`.
- `bedrock usage --month 2026-04` shows one past month's days and models, without the budget.
- If `bedrock usage` reports no pause threshold after your admin upgrades the setup, upgrade your
  `bedrock` CLI to the latest release so it reads the SNS pause notification.

| Message | What to do |
| --- | --- |
| `your role cannot read its budget yet` or `Your role may not read its daily usage` | Your role predates them: ask your admin to run `bedrock-admin apply` |
| `... bedrock-admin 1.2 or later, and yours is older` | Your admin must upgrade `bedrock-admin`, then run `apply` |
| `No daily usage yet` | The account hasn't written your file yet; it appears the morning after `apply` |
| `AWS has not refreshed this budget for ...` | AWS is late; nothing to fix. Your spend may be higher than shown |
| `the daily run may have stopped` | Ask your admin: see [A daily run that fails](admin-guide.md#a-daily-run-that-fails) |

### On the web

If your organization runs the fleet web app (`bedrock-fleet-web`), its **My usage** page shows this
month's spend, limit, forecast, status and models, with charts of this month against last and of
past months. Its **Month** list (or a bar in the trend chart) opens a past month: its spend, days
and models, with today's limit and status. Ask your admin for the address, then:

```text
$ bedrock web login https://fleet.example.com
Signed in as arn:aws:sts::111122223333:assumed-role/bedrock-user-dev-achen/achen
```

- It opens the page in your browser; `--no-browser` prints a link to open within 60 seconds.
  `BEDROCK_FLEET_URL` saves typing the address.
- It signs in with the `bedrock` profile (or `AWS_PROFILE`, or `--profile`), so you see only your
  own usage (admins use `bedrock-admin web login` or `bedrock-fleet web login`; see
  [Which `web login` command?](fleet-web-guide.md#which-web-login-command)). Your AWS credentials
  never reach the app ([how](fleet-web-guide.md#signing-in)). The sign-in lasts 8 hours by default.
- Until your admin's setup reports to the fleet, the page says so.

## Which models you may use

```text
$ bedrock models
Your admin allows these models in us-east-1 (profile bedrock):

  us.anthropic.claude-opus-4-1
  us.anthropic.claude-opus-5-5
  us.anthropic.claude-sonnet-5-5
  us.anthropic.claude-haiku-5-5
```

It reads your personal role's policy with the `bedrock` profile and lists the IDs to use in Claude
Code or the desktop app, for your profile's region: `us.` or `eu.` inference profiles (plus any
`global.` model your admin lists). `--json` prints it as JSON.

- If your admin allows any Claude model except Fable and any OpenAI model, it says so and lists the
  built-in models; other Claude and OpenAI models work once your admin has enabled them in the
  account.
- `can't read its policy yet`: your role predates `bedrock models`, so it lists only the built-in
  models. Ask your admin to run `bedrock-admin apply`.
- A paused role still lists its models; `bedrock usage` shows whether you are paused.

## If something goes wrong

Run `bedrock doctor`. It stops at the first failed setup check (the model checks all run) and prints
the fix under it:

| Failed check | Message | Fix |
| --- | --- | --- |
| `profile` | `no profile bedrock in <file>` | Run the `bedrock setup` command your admin sent |
| `profile` | `missing role_arn, ...` | The command `doctor` prints, or the one your admin sent plus `--yes` |
| `profile` | `<key> has a comment at the end of the line` | Put comments on their own line, or run `bedrock setup --yes` |
| `SSO sign-in` | Your SSO session expired or you are not signed in | `bedrock login --profile <profile>` |
| `SSO sign-in` | `signed in as ...: ... not an SSO login` (or `sign in with bedrock login ...`) | Set `source_profile` to your SSO or IAM user profile, or run `bedrock setup --source-profile <profile> --yes` |
| `sign-in` | The access key of the IAM user profile doesn't work | `bedrock configure access-key --profile-name <profile>` with a valid key; ask your admin for a new one |
| `session name` | `role_session_name is ..., but it must be your email` (IAM user) | `bedrock setup --yes` |
| `session name` | `role_session_name is ..., but it must be exactly your SSO email ...` | `bedrock setup --yes` |
| `permission-set access` | `cannot use <role ARN>: ... AccessDenied` | Ask your admin to onboard you with the address shown under `SSO sign-in` (not an alias), and check `role_arn` if they gave you one. Or ask them to let your SSO permission set use the `bedrock-users` roles. With an IAM user: ask them to onboard your email with `iam_user: <name>`. |
| `personal role` | The profile can't get credentials | `bedrock setup --yes` |
| `personal role` | `region <region> rejects your credentials: it's an opt-in region ...` | The account hasn't enabled that region. Run the command `doctor` prints, with another region if you like, or ask your admin to enable the region. |
| `model <id>` | `AccessDeniedException ...`, and the fix starts with `PAUSED` | Your Bedrock access is paused: `doctor` read this from your budget. It comes back on the 1st, or ask your admin to unpause you. See [When you're paused](#when-youre-paused). |
| `model <id>` | `AccessDeniedException ... explicit deny in an identity-based policy` | A policy other than the pause denies the call: send your admin the message. |
| `model <id>` | `AccessDeniedException (AWS gave no reason)` | Your admin doesn't allow this model, or a policy denies it: ask your admin. For a `global.` ID, try the `us.` or `eu.` ID from `bedrock claude`. |
| `model <id>` | `AccessDeniedException ... no identity-based policy allows` | Your admin doesn't allow this model. A `global.` ID works only when listed: run `bedrock claude` for the `us.` or `eu.` IDs. |
| `model <id>` | `AccessDeniedException ... service control policy` | Your organization blocks the call: ask your admin |
| `model <id>` | `AccessDeniedException`, on another model | Your role may only call Anthropic Claude models (not Fable), OpenAI models, and Ergo 1.0, Kimi K3.1, Grok 4.7, GLM 5.3 and GLM 5.4, and only the ones your admin allows. Ask your admin if you need this one. |
| `model <id>` | `ValidationException` or not found | The model is not offered in your region. Use another model, or ask your admin for the right region. |
| `uvx` (warning) | Not on your PATH (only when web search is on) | Install [uv](https://docs.astral.sh/uv/getting-started/installation/) for web search in Claude Code |
| `web search` | `gateway answered 401` | The gateway rejected the request's signature, most often because your computer's clock is more than 5 minutes off: turn on automatic time (Linux: `sudo timedatectl set-ntp true`) and run `bedrock doctor` again |
| `web search` | `gateway answered 403` | You're paused, or your role predates web search: ask your admin |

> [!NOTE]
> `doctor` prints the fix with your profile's `--id` (or `--role-arn`) and `--profile-name`, such as
> `bedrock setup --id rancher --yes`. Without `--id`, setup takes it from the existing profile. Keep
> any other option you first used, such as `--source-profile` (always with an IAM user).

`bedrock setup` itself can stop with:

| Message | Fix |
| --- | --- |
| `no --id: pass the id of your admin's setup ...` | Run the exact command your admin sent; ask them for the id if you lost it. Setup needs `--id` only when the profile doesn't exist yet. |
| `you can't use <role ARN>, so the profile is unchanged` | Check `--id` (or `--role-arn`) against the command your admin sent: a wrong id points at a role that doesn't exist. If it matches, ask your admin to onboard the email shown. A user added by `apply` can use the role a minute or so later. |
| `no SSO profile in <file>` | Configure an SSO profile as shown in Step 1 first, or pass `--source-profile` |
| `several SSO profiles in <file> (...)` | Pass `--source-profile <profile>` (it asks when run in a terminal) |
| `IAM user <name> has no owner tag ...` | Ask your admin to onboard you with `iam_user: <name>`, or pass `--email <your email>` |
| `profile <name> has no region` | Pass `--region`. Your admin knows the Bedrock region. |
| `reading your identity with profile <profile> ...` | Sign in first, with the command it prints |
| `the profile exists: run again with --yes to replace it` | Run `bedrock setup --yes` |

After your admin removes you, `doctor` stops at your role:

```text
$ bedrock doctor
ok    profile: bedrock in /Users/achen/.aws/config
ok    SSO sign-in: achen@example.com (profile bedrock-sso)
FAIL  permission-set access: cannot use arn:aws:iam::111122223333:role/bedrock-users/bedrock/bedrock-user-bedrock-achen: AccessDenied: User: arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_Dev_abc123/achen@example.com is not authorized to perform: sts:AssumeRole on resource: arn:aws:iam::111122223333:role/bedrock-users/bedrock/bedrock-user-bedrock-achen
      fix: ask your admin to onboard achen@example.com (and check role_arn, if they gave you one), or to let your SSO permission set use the bedrock-users roles
```

In Claude Code, if it uses the wrong identity or account, run `/login` again, pick the `bedrock`
profile and check with `/status`.

## When you're paused

When you reach your limit, AWS Budgets attaches a deny policy to your personal role. Bedrock calls
fail with `AccessDeniedException`, and you get an email from AWS Budgets. `bedrock doctor` reports
it on the model checks:

```text
$ bedrock doctor
ok    profile: bedrock in /Users/achen/.aws/config
ok    SSO sign-in: achen@example.com (profile bedrock-sso)
ok    permission-set access: may use arn:aws:iam::111122223333:role/bedrock-users/bedrock/bedrock-user-bedrock-achen
ok    personal role: arn:aws:sts::111122223333:assumed-role/bedrock-user-bedrock-achen/achen@example.com
FAIL  model us.anthropic.claude-opus-5-5: AccessDeniedException
      fix: your Bedrock access is paused (monthly budget used up, or paused by your admin): ask your admin, or wait for the 1st
FAIL  model us.anthropic.claude-sonnet-5-5: AccessDeniedException
      fix: your Bedrock access is paused (monthly budget used up, or paused by your admin): ask your admin, or wait for the 1st
FAIL  model us.anthropic.claude-haiku-5-5: AccessDeniedException
      fix: your Bedrock access is paused (monthly budget used up, or paused by your admin): ask your admin, or wait for the 1st
...
```

`bedrock usage` tells you why: `PAUSED: monthly budget used up`, or `PAUSED by your admin` with
their reason. Billing runs behind, so the pause can come a few hours after you cross the limit.

- Your access comes back by itself on the 1st of next month.
- If you need it sooner, ask your admin. They can raise your limit, or unpause you for the rest of
  the month. Access returns within about a minute.
- Your admin can also pause you by hand, for example when a script runs away. That pause stays until
  they remove it, also past the 1st.
- Don't switch to another profile to keep working: that spend has no budget, shows up in your
  admin's report, and may be blocked.
