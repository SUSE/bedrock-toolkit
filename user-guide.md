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
  - [Running an agent for hours or days](#running-an-agent-for-hours-or-days)
  - [Web search](#web-search)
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

`bedrock configure sso` (or `bedrock configure access-key`) creates the profile you sign in with,
once ([Step 1](#step-1-create-your-sign-in-profile)). Later, `bedrock login` signs you in again
when the session expires. Then add the printed settings to Claude Code (or the Claude desktop app). Each step is explained
below; click the folded sections for sample output and details.

## How it works

- You use Bedrock through a personal AWS role that only you can use, from your SSO login (or, if
  your admin gave you one, an IAM user's access key).
- You can use Anthropic Claude models, except the Claude Fable family, which is not approved. Your
  admin may allow only some of them, but Claude Opus, Sonnet and Haiku 5.5 are always allowed.
  `bedrock models` lists the ones you may use.
- You have a monthly budget. You get an email from AWS Budgets when you pass the alert threshold
  (usually 80%). When you reach your limit, your Bedrock access is paused until your admin unpauses
  you, or until the 1st of next month.

## Why use your personal role

Calls through your personal role (the `bedrock` profile) count toward your budget and are capped.
Calls from any other profile still show your email in the admin's report, but have no budget, no
alert and no cap, and may be blocked.

<details>
<summary>Personal role compared with other profiles</summary>

You can call Bedrock from other profiles, such as an `AWSAdministratorAccess` SSO login, but
please don't. Those calls are not anonymous: billing still records your SSO email, and your admin
sees them in the monthly `usage` report. What you lose is everything else:

| | Personal role (`bedrock` profile) | Any other profile |
| --- | --- | --- |
| Who made the call | Your email | Your email (found later in a report) |
| Counts toward your budget | Yes | No |
| Alert email before the limit | Yes | No |
| Pause at the limit | Yes | No, so there is no limit at all |
| Cost charged to your team or product | Yes | No, it shows as untracked spend |
| What a coding agent such as Claude Code can do in AWS | Only call Claude models | Everything that profile allows |

Your admin may also block model calls from other SSO profiles. Then the personal role is the only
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

- You can sign in to the AWS account with SSO. `bedrock configure sso`, in the commands your admin
  sends, creates your SSO profile in `~/.aws/config` ([Step 1](#step-1-create-your-sign-in-profile)). Without SSO, your admin gives you an IAM user's access key
  instead; see [Sign in with an IAM user access key](#sign-in-with-an-iam-user-access-key).
- You don't need the AWS CLI: `bedrock` creates the profiles, signs in and reads your spend itself.
- The `bedrock` CLI is installed (macOS or Linux; other ways: [README](README.md#install)):

  ```bash
  curl -fsSL https://raw.githubusercontent.com/SUSE/bedrock-toolkit/main/install.sh | sh -s -- bedrock
  ```
- Your admin has onboarded you with your SSO username, the email you sign in with (not an alias).
  If you're not sure which one that is, sign in ([Step 1](#step-1-create-your-sign-in-profile)), run this with
  your SSO profile and send your admin the address after `SSO user` (here `achen@example.com`):

  ```bash
  bedrock whoami --profile <your-sso-profile>
  ```

  ```
  Profile:  bedrock-sso
  Account:  111122223333
  Identity: SSO user achen@example.com, permission set Developer
  ARN:      arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_Developer_abc123/achen@example.com
  ```
- If your SSO email doesn't receive mail, give your admin your real mailbox address for the budget
  emails.

## Setup

### Step 1. Create your sign-in profile

Run the `bedrock configure sso ...` part of the line your admin sent you (they get it from
`apply`), once:

```bash
bedrock configure sso --start-url https://example.awsapps.com/start --sso-region us-east-1 --account 111122223333 --role Developer --region us-west-2
```

It signs you in: it opens your browser on the SSO sign-in page with the code filled in; approve it
there. Where no browser can open (over SSH, or with `--no-browser`), open the printed URL anywhere
and enter the code. Without `--account` or `--role`, it lists the accounts and permission sets you
may use and asks which one (only one: it takes it). On a terminal it asks for a missing start URL
or SSO region (ask your admin). It writes the profile `bedrock-sso` (or `--profile-name <name>`) to
`~/.aws/config`, keeps the previous file as `config.bak`, and reuses a profile that already has the
same sign-in instead of adding another:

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

You can also write these blocks yourself, or use `aws configure sso` if you have the AWS CLI. If you
already have an SSO profile for the account, skip this step and sign in to it:

```bash
bedrock login --profile <your-sso-profile>
```

`bedrock login` is also how you sign in again when the session expires. It writes the token where
the AWS CLI and SDKs look (`~/.aws/sso/cache`), so `aws sso login` works just as well. Without
`--profile` it signs in to the SSO profile behind your `bedrock` profile once Step 2 wrote it, and
before that to the only SSO sign-in in `~/.aws/config` (one SSO profile, or several that share one
`sso-session`).

### Sign in with an IAM user access key

If your admin gave you an IAM user's access key instead of SSO, the line they sent starts with
`bedrock configure access-key`:

```bash
bedrock configure access-key
```

```
Access key ID of your IAM user: AKIAIOSFODNN7EXAMPLE
Secret access key (not shown):

Wrote access key AKIAIOSFODNN7EXAMPLE to /home/achen/.aws/credentials as profile bedrock-key.
```

It writes the key to `~/.aws/credentials` (or `$AWS_SHARED_CREDENTIALS_FILE`) as profile
`bedrock-key` (`--profile-name <name>` picks another name) and keeps the previous file as
`credentials.bak`. Without a terminal, it reads the key ID and the secret as two lines from stdin.
Run it again with a new key to replace it. A key profile you already have works too: pass it to
`bedrock setup --source-profile <profile>`.

Then `bedrock setup --id <id> --source-profile bedrock-key --default-region us-east-1` (the rest of
the line) takes the region from `--region`, else the key profile, else `--default-region` (your
admin's setup region).

`setup` reads your email from the IAM user's `owner` tag, which your admin's `apply` set; if it can't,
pass `--email <your email>`. The profile it writes has `source_profile = bedrock-key` and your email as
`role_session_name`. The access key itself can't call models: only the `bedrock` profile can. Your
budget counts any Bedrock calls made with the access key (only Bedrock, nothing else on AWS), and
when you're paused the access key is denied too.
`bedrock doctor` shows `sign-in: IAM user <name> (profile bedrock-key)` instead of `SSO sign-in`.

### Step 2. Write your Bedrock profile

Run the command your admin sent you. It always has `--id`, the id of your admin's setup:

```bash
bedrock setup --id <id>
```

It writes a `[profile bedrock]` block in `~/.aws/config` (or `$AWS_CONFIG_FILE`) for your personal role, then runs
`bedrock doctor`. It signs in with the profile of Step 1: the only SSO profile, else
`--source-profile <profile>`.

<details>
<summary>What it writes, and options</summary>

```ini
[profile bedrock]
role_arn = arn:aws:iam::111122223333:role/bedrock-users/bedrock/bedrock-user-bedrock-achen
source_profile = bedrock-sso
role_session_name = achen@example.com
region = us-west-2
```

- It reads your SSO identity to find the account and your SSO email, and derives your personal role
  from the email.
- `role_session_name` is set to your exact SSO email. The role only trusts that session name.
- The region comes from your SSO profile. The command your admin sends always has `--id <id>`, the id of their setup
  (one AWS account can hold several setups; you may be in more than one, with a role in each: use
  `--profile-name` to keep their profiles apart), or `--role-arn` when your role has a custom name. If
  your admin's setup id uses `-` or `_` separators (such as `rancher-qa`), `--id` accepts either that
  spelling or the stripped form (`rancherqa`). It
  has `--region` when Bedrock runs in another region. You need `--id` only the first time: run again,
  `bedrock setup` takes it (or the `--role-arn`) from the existing profile.
- Before writing, it checks that you can use your personal role. If you can't (a mistyped `--id`, or
  you aren't onboarded yet), it stops and leaves the profile unchanged.
  Outside a US or EU region the default models are `global.` ones, and `setup` prints a note: if your
  admin allows only `us.` or `eu.` models, pass a matching `--region`. Opt-in regions (for example
  `ap-east-1` or `ap-east-2`) work only when your admin's account has enabled them.
- It keeps the previous file as `config.bak`. If a `bedrock` profile already exists, it shows the
  old and new block and asks before replacing it. `--yes` replaces it without asking.
- If you have several SSO profiles, it asks which one you sign in with, or pass
  `--source-profile <profile>`.
- `--profile-name` writes a profile with another name.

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

By default it tests the built-in models (now Claude Opus, Sonnet and Haiku 5.5), which your admin
always allows and enables, through your profile's region's inference profiles: `us.` or `eu.` in
the US and EU, `global.` elsewhere. Each test call costs a
fraction of a cent. Test another model with `--model <id>` (repeatable); `bedrock models` lists the
ones you may use. `--json` prints the checks as JSON. It exits 2 when
a check fails, and prints the fix under it. See [If something goes wrong](#if-something-goes-wrong).

</details>

### Step 4. Set up Claude Code

```bash
bedrock claude
```

It makes one test call with Claude Code and prints the settings to add, for Claude Code and for the
Claude desktop app. It never changes your Claude settings: you add them yourself. If your admin
turned on web search, it also prints how to add it to both; see [Web search](#web-search).

- Your personal role can only call Claude models. For any other AWS command, use your SSO (or access key) profile.
- Credentials renew automatically; see [How long a session lasts](#how-long-a-session-lasts).
- With an IAM user access key, `bedrock claude` leaves out `awsAuthRefresh`: there is no sign-in
  to renew.
- To change the profile or region later, edit the settings or run `/setup-bedrock` again.

<details>
<summary>Sample output</summary>

```text
$ bedrock claude
Testing Claude Code with the bedrock profile (one short call; your Claude Code settings are not used)...

ok    Claude Code with us.anthropic.claude-sonnet-5-5: answered OK

Claude Code settings for the bedrock profile. bedrock doesn't write them; add them yourself:

  {
    "awsAuthRefresh": "bedrock login --profile sso",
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

### How long a session lasts

Your personal role's credentials last one hour, and the AWS CLI, the SDKs and Claude Code fetch new
ones by themselves. What ends a session is the sign-in behind your source profile:

| You sign in with | Lasts | When it ends |
| --- | --- | --- |
| SSO (`bedrock login`) | Your organization's IAM Identity Center session length, 8 hours by default | Claude Code runs `awsAuthRefresh` (`bedrock login`) and displays a browser URL and code; or run it yourself |
| IAM user access key | Until the key is deactivated or rotated | Nothing to renew |

A longer SSO session is set by whoever runs IAM Identity Center for your organization (up to 90
days), not by your Bedrock admin. It applies only to SSO profiles with an `sso_session` (what
the configuration example below uses). With Microsoft AD or an external IdP behind Identity Center, the
shorter of the two sessions applies. The permission set's own 1 to 12 hour limit doesn't matter:
the AWS CLI renews those credentials while the SSO session lasts. A pause stops both within seconds.

<details>
<summary>How the test works, and keeping models up to date</summary>

The test runs `claude -p` once in a temporary, empty config folder (`CLAUDE_CONFIG_DIR`) with no
tools, MCP servers, hooks or plugins, and removes it afterwards, so your own Claude Code settings and
login are untouched. When it fails, it prints the fix and exits 2; the settings are printed anyway.
Without `claude` on your PATH, or with `--no-test`, it only prints the settings. The last block
holds the values to enter in the Claude desktop app's Amazon Bedrock settings; the AWS CLI path line
appears when `aws` is on your PATH (the app may not see your shell's PATH). `--model` picks the
test model.

The model IDs are the standard defaults (Claude Opus, Sonnet and Haiku 5.5). Your settings are yours
to keep up to date: if your admin announces other models, change the model IDs in your Claude Code
settings and the desktop app's model list, and check one with `bedrock doctor --model <id>`.
`bedrock models` lists every model you may use.

</details>

### Running an agent for hours or days

A coding agent that runs unattended for hours or days (Claude Code in a long session, a CI job, an
agent built on an AWS SDK) can use the `bedrock` profile the same way, if:

- **It uses the profile, not exported keys.** Set `AWS_PROFILE=bedrock` (and `AWS_REGION`), or the
  settings `bedrock claude` prints, so the SDK renews the one-hour role credentials by itself. Don't
  hand it `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` from
  `aws configure export-credentials`: nothing renews those, and they stop working within an hour.
- **Its sign-in outlives the run.** With an
  [IAM user access key](#sign-in-with-an-iam-user-access-key) there is nothing to renew, so this is
  the choice for runs of a day or more. With SSO the agent stops when the SSO session ends (8 hours
  by default): `awsAuthRefresh` opens a browser that nobody answers. Run `bedrock login` right
  before you start it, or ask whoever runs IAM Identity Center for a longer session.
- **It stops on a pause.** When you reach your limit, every call fails with
  `AccessDeniedException` until your admin unpauses you or the month ends. Make sure the agent stops
  or waits rather than retrying in a loop, and check `bedrock usage` before a long run.

> [!WARNING]
> Don't use Bedrock API keys for this: your admin's budget doesn't count them, and short-term keys
> last at most 12 hours.

### Web search

Claude Code's own web search doesn't work on Bedrock. If your admin turned on web search,
`bedrock claude` also runs one test search and prints an MCP server to add to Claude Code. Without
it, there is no web search section in the output.

1. Install [uv](https://docs.astral.sh/uv/getting-started/installation/): Claude Code starts the
   server with `uvx`.
2. Run the `claude mcp add-json web-search ... --scope user` command that `bedrock claude` prints.
   `--scope user` makes it work in every project. If you start Claude Code for work with
   `CLAUDE_CONFIG_DIR=~/.claude-work`, put that in front of the command too.
3. Add this line to `~/.claude/CLAUDE.md` (or `~/.claude-work/CLAUDE.md`), because Claude sometimes
   uses WebFetch on a guessed URL instead of searching:
   `For web searches, use the web-search MCP tool. Use WebFetch only to read specific URLs.`
4. In Claude Code, `/mcp` shows `web-search` as connected. Ask something that needs a search.
   On the first start `uvx` downloads the proxy, which can take longer than Claude Code waits: if
   `web-search` shows as pending or failed, restart Claude Code, or start it once with
   `MCP_TIMEOUT=60000`.

- Each search costs about $0.007, paid by the account: it doesn't count against your monthly
  budget. When you're paused, search stops too.
- The server is AWS's `mcp-proxy-for-aws`, signing each call with the `bedrock` profile. Searches go
  to AWS only.
- When you share search results, keep the source links Claude shows: the search service's terms ask
  for it.
- For the Claude desktop app in Amazon Bedrock mode, add it under Configure third-party inference,
  Connectors, Managed MCP servers, as a local (stdio) server with the command and arguments
  `bedrock claude` prints. Not Streamable HTTP: the gateway needs AWS-signed requests, which only
  the local proxy makes. Then Sign in & test, save, and quit and reopen the app.
- `bedrock doctor` checks that you may use the gateway (no search, free), and warns when `uvx` isn't
  installed: only Claude Code's web search needs it.
  `bedrock claude --no-search-test` skips the test search.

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

Web search works from any region: the gateway lives in your admin's region, which `bedrock claude`
finds and puts in `--region`, so it can differ from your profile's region.

## Check your spend

```text
$ bedrock usage --days 5
Budget     bedrock-bedrock-achen, May 2026 (resets Jun 1)
Spent      $42.50 of $100.00 (42%)
Forecast   $90.00 by the end of the month
Pauses at  $100.00 (100%)
Access     active
As of      May 14 06:30 UTC (AWS refreshes budgets a few times a day)

Per day (from the cost export, as of May 13 22:00 UTC)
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

It reads only your own budget, your own role and your own usage file, with the `bedrock` profile;
`--json` prints the same as JSON. The per-day part shows the last 14 days (`--days N`, up to 62) and
comes from a file your account writes for you every day at 07:00 UTC from its cost export. Both lag:
AWS refreshes the budget a few times a day and the cost export up to a day late, so the last hours
aren't in them yet, and days marked `*` may still grow.

`bedrock usage --month 2026-04` shows one month's days and models, without the budget.

If it says your role cannot read its budget, or may not read its daily usage, your role predates
them: ask your admin to run `bedrock-admin apply`. If it says daily usage needs bedrock-admin 1.2 or
later, your admin must first upgrade `bedrock-admin`, then run `apply`. `No daily usage yet` means the account hasn't written your file
yet; it appears the morning after `apply`.

### On the web

If your organization runs the fleet web app (`bedrock-fleet-web`), you can see the same on its **My
usage** page: this month's spend, your limit and what's left, the forecast, whether you are active
or paused, your models this month, and charts of this month against last (with your limit) and of your
last months. Its **Month** list shows a past month too: its spend, days with usage and models
(your limit and status are today's, as the app doesn't keep past ones); a month in the trend chart
opens it. Ask your admin for its address, then:

```text
$ bedrock web login https://fleet.example.com
Signed in as arn:aws:sts::111122223333:assumed-role/bedrock-user-dev-achen/achen
```

It opens the page in your browser; `--no-browser` prints a link to open within 60 seconds instead.
`BEDROCK_FLEET_URL` saves typing the address. It signs in with the `bedrock` profile (or
`AWS_PROFILE`, or `--profile`), so your personal role decides what you see: your own usage, nobody
else's. Your AWS credentials aren't sent to the app: the CLI signs a request that only lets the app
ask AWS who you are, once, for a few minutes. The app shows your setup's data only once your
admin's setup reports to the fleet; until then it says so. The sign-in lasts 8 hours by default.

## Which models you may use

```text
$ bedrock models
Your admin allows these models in us-east-1 (profile bedrock):

  us.anthropic.claude-opus-4-1
  us.anthropic.claude-opus-5-5
  us.anthropic.claude-sonnet-5-5
  us.anthropic.claude-haiku-5-5
```

It reads your personal role's policy with the `bedrock` profile and lists the models to use from the
profile's region: `us.` or `eu.` inference profiles in the US and EU, `global.` elsewhere (a
`global.` model your admin lists shows too). Use these
IDs in Claude Code or the desktop app's model list. When your admin allows any Claude model except
Fable, it says so and lists the built-in models, which your admin always enables; other Claude
models work once your admin has enabled them in the account. If it says your role can't read its
policy yet, your role predates `bedrock models`: ask your admin to run `bedrock-admin apply`. It
then lists only the built-in models. `--json` prints the same as JSON. A paused role still lists
its models: `bedrock usage` shows whether you are paused.

## If something goes wrong

Run `bedrock doctor`. It stops at the first failed setup check (the model checks all run) and prints
the fix under it:

| Failed check | Message | Fix |
| --- | --- | --- |
| `profile` | `no profile bedrock in <file>` | Run the `bedrock setup` command your admin sent |
| `profile` | `missing role_arn, ...` | The command `doctor` prints, or the one your admin sent plus `--yes` |
| `profile` | `<key> has a comment at the end of the line` | Put comments on their own line, or run `bedrock setup --yes` |
| `SSO sign-in` | Your SSO session expired or you are not signed in | `bedrock login --profile <profile>` |
| `SSO sign-in` | `signed in as ..., not with SSO` (or `sign in with bedrock login ...`) | Set `source_profile` to your SSO or IAM user profile, or run `bedrock setup --source-profile <profile>` |
| `sign-in` | The access key of the IAM user profile doesn't work | `bedrock configure access-key --profile-name <profile>` with a valid key; ask your admin for a new one |
| `session name` | `role_session_name is ..., but it must be your email` (IAM user) | `bedrock setup --yes` |
| `session name` | `role_session_name is ..., but it must be exactly your SSO email ...` | `bedrock setup --yes` |
| `permission-set access` | `cannot use <role ARN>: ... AccessDenied` | Ask your admin to onboard you with the address shown under `SSO sign-in` (not an alias), and check `role_arn` if they gave you one. Or ask them to let your SSO permission set use the `bedrock-users` roles. With an IAM user: ask them to onboard your email with `iam_user: <name>`. |
| `personal role` | The profile can't get credentials | `bedrock setup --yes` |
| `personal role` | `region <region> rejects your credentials: it's an opt-in region ...` | The account hasn't enabled that region. Run the command `doctor` prints, with another region if you like, or ask your admin to enable the region. |
| `model <id>` | `AccessDeniedException ...`, and the fix starts with `PAUSED` | Your Bedrock access is paused: `doctor` read this from your budget. It comes back on the 1st, or ask your admin to unpause you. See [When you're paused](#when-youre-paused). |
| `model <id>` | `AccessDeniedException ... explicit deny in an identity-based policy` | A policy other than the pause denies the call: send your admin the message. |
| `model <id>` | `AccessDeniedException (AWS gave no reason)` | Your admin doesn't allow this model, or a policy denies it: ask your admin. If the model starts with `global.`, try a US or EU region: `bedrock setup --region us-east-1 --yes`, with the options your admin sent you. |
| `model <id>` | `AccessDeniedException ... no identity-based policy allows` | Your admin doesn't allow this model. If the model starts with `global.`, your profile's region isn't a US or EU one: when your admin allows `us.` or `eu.` models, run `bedrock setup --region us-east-1 --yes` (or an EU region). |
| `model <id>` | `AccessDeniedException ... service control policy` | Your organization blocks the call: ask your admin |
| `model <id>` | `AccessDeniedException`, on a non-Claude model | Your role may only call Anthropic Claude models (not Fable), and only the ones your admin allows. Ask your admin if you need this one. |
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
| `reading your SSO identity ...` | Sign in first, with the command it prints |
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
their reason.

The pause can come a few hours after you cross the limit, because billing runs behind.

- Your access comes back by itself on the 1st of next month.
- If you need it sooner, ask your admin. They can raise your limit, or unpause you for the rest of
  the month. Access returns within about a minute.
- Your admin can also pause you by hand, for example when a script runs away. That pause stays until
  they remove it, also past the 1st.
- Don't switch to another profile to keep working. That spend isn't counted against your budget,
  shows up in your admin's report, and may be blocked.
