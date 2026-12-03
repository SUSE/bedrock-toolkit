# bedrock-toolkit

Tools to give a team model access on Amazon Bedrock: each person signs in with SSO (or, without SSO,
an IAM user's access key) to their own role, has a monthly budget, and is paused alone when they
reach it. Admins manage everyone from one file; users set up their machine with one command.

## What's in the toolkit

| Program | For | What it does |
| --- | --- | --- |
| `bedrock-admin` | Account admins | Sets up the AWS account and manages users, budgets and pauses from `bedrock.yaml` |
| `bedrock` | Users | Writes the AWS profile of their personal role, checks it, lists the models they may use, tests Claude Code, shows their spend |
| `bedrock-fleet` | Central & group admins | Manages the central report bucket, fleet groups and account mappings, and reads fleet spend reports from the CLI |
| `bedrock-fleet-web` | Central, group & account admins, users | Serves the fleet dashboard, reports, access/audit views and per-user My usage on the web with AWS sign-in |
| `monthly-unpause` | The account | A Lambda that saves a snapshot and re-arms every pause on the 1st of the month. Built into `bedrock-admin`, deployed by `apply` |

## Features

- **Personal access**: each user gets an IAM role tagged with their SSO email, which can call any
  Claude model (except Fable), or only the ones listed in `models:` plus the built-in baseline
  models (Claude Opus, Sonnet and Haiku 5.5).
- **A budget per person**: AWS bills each Bedrock call with that tag, and a budget per user tracks it,
  with email alerts.
- **Pausing only that person**: at the limit, the budget attaches a deny policy to that user's role
  (and IAM user, if they have one). A monthly renewal process re-arms it. Admins can also pause
  and unpause by hand.
- **Users without SSO**: `iam_user:` lets someone sign in with an existing IAM user's access key.
  They still call models only through their personal role, with the same budget and pause.
- **One file, plan and apply**: `bedrock.yaml` lists the settings and the users. `plan` shows what
  differs from the account, `apply` makes them match, and `export` writes the file back from the account.
- **Usage reports**: spend per user or per product, and spend that bypasses personal roles, and who has set up.
- **Central reporting** (optional): each setup can send a short report (user counts, spend, settings)
  to one S3 bucket that a central admin owns, to follow many teams' setups.
- **Several setups**: each `bedrock.yaml` has an `id` (required) that every AWS name carries,
  so several setups, each with its own users, budgets and models, can share one AWS account, and
  one admin can run setups in several accounts.
- **Web search** (optional): Claude Code's and the desktop app's own search doesn't work on Bedrock,
  so the toolkit adds a gateway that personal roles may call and the pause also blocks. Search cost
  ($7 per 1,000) is not budgeted per user; budgets cover only Bedrock model spend.

## How it works

An account admin provisions each person's IAM role, budget and the scheduled Lambda from
`bedrock.yaml` with `bedrock-admin apply`. Users run `bedrock setup` to call Amazon Bedrock through
their own tagged role (`bedrock-user-<id>-<name>`), so AWS Budgets alerts or pauses only that person
at their limit (`bedrock-deny-<id>`) until the monthly Lambda snapshots spend and re-arms pauses on
the 1st; optionally, daily reports flow to a central S3 bucket for `bedrock-fleet` and
`bedrock-fleet-web`.

```mermaid
flowchart TB
    subgraph admin["Admin setup"]
        yaml["<b>bedrock.yaml</b><br/>settings, users, limits"] --> apply["<b>bedrock-admin apply</b>"]
    end

    subgraph runtime["Per-user access, billing &amp; pause"]
        user["<b>User</b><br/>SSO login or<br/>IAM user key"] -->|"profile 'bedrock'<br/>(bedrock setup)"| role["<b>Personal role</b><br/>bedrock-user-&lt;id&gt;-&lt;name&gt;<br/>allowed models · owner=&lt;email&gt;"]
        role -->|"bedrock:InvokeModel"| bedrock["<b>Amazon Bedrock</b><br/>billing records<br/>caller &amp; tags"]
        bedrock -->|"iamPrincipal/owner"| budget["<b>AWS Budget</b><br/>bedrock-&lt;id&gt;-&lt;name&gt;"]
        budget -->|"alert_at_percent"| alert["<b>Alert email</b>"]
        budget -->|"pause_at_percent"| deny["<b>Paused</b><br/>attach bedrock-deny-&lt;id&gt;<br/>to role &amp; IAM user"]
        deny -.->|"blocks calls"| role
        lambda["<b>Monthly Lambda</b><br/>bedrock-monthly-unpause-&lt;id&gt;"] -->|"1st 06:00 UTC:<br/>snapshot &amp; re-arm"| budget
    end

    subgraph central["Central reporting (optional)"]
        bucket["<b>Central S3 bucket</b><br/>reports &amp; daily usage"] --> fleet["<b>bedrock-fleet</b> CLI &amp;<br/><b>bedrock-fleet-web</b>"]
    end

    apply -->|"provisions roles, budgets &amp; Lambda"| runtime
    lambda -.->|"daily 07:00 UTC"| bucket
```

## Install

macOS and Linux, amd64 and arm64. The installer needs only `sh` and `curl`:

```bash
# Users
curl -fsSL https://raw.githubusercontent.com/SUSE/bedrock-toolkit/main/install.sh | sh -s -- bedrock
# Admins
curl -fsSL https://raw.githubusercontent.com/SUSE/bedrock-toolkit/main/install.sh | sh -s -- bedrock-admin
# Central admins and group readers
curl -fsSL https://raw.githubusercontent.com/SUSE/bedrock-toolkit/main/install.sh | sh -s -- bedrock-fleet
```

It installs the latest release to `/usr/local/bin`, or `~/.local/bin` when that isn't writable, after
checking the download against `checksums.txt`. Name several CLIs to install them all. `VERSION` picks
another release and `INSTALL_DIR` another directory; set them on `sh`:

```bash
curl -fsSL https://raw.githubusercontent.com/SUSE/bedrock-toolkit/main/install.sh | VERSION=v1.2.0 INSTALL_DIR=~/bin sh -s -- bedrock bedrock-admin
```

**Windows:** Download the `.zip` archive for your architecture from the [releases page](https://github.com/SUSE/bedrock-toolkit/releases), extract it, and place `bedrock.exe`, `bedrock-admin.exe` or `bedrock-fleet.exe` in a directory on your `PATH`.

<details>
<summary>Release files and building from source</summary>

| File | Contents |
| --- | --- |
| `bedrock-admin_<version>_<os>_<arch>.tar.gz` | `bedrock-admin` (macOS, Linux) |
| `bedrock-admin_<version>_windows_<arch>.zip` | `bedrock-admin.exe` (Windows) |
| `bedrock_<version>_<os>_<arch>.tar.gz` | `bedrock` (macOS, Linux) |
| `bedrock_<version>_windows_<arch>.zip` | `bedrock.exe` (Windows) |
| `bedrock-fleet_<version>_<os>_<arch>.tar.gz` | `bedrock-fleet` (macOS, Linux) |
| `bedrock-fleet_<version>_windows_<arch>.zip` | `bedrock-fleet.exe` (Windows) |
| `bedrock-fleet-web_<version>_<os>_<arch>.tar.gz` | `bedrock-fleet-web`, the fleet web app (macOS, Linux; also a container image) |
| `checksums.txt` | SHA-256 of every archive |

`<os>` is `darwin` (macOS) or `linux`, and `<arch>` is `amd64` or `arm64`. Windows releases are packaged as `.zip` files containing `.exe` binaries. To install by hand, download the archive from the [releases page](https://github.com/SUSE/bedrock-toolkit/releases), unpack it, and put the binary on your `PATH`.

With Go installed, you can also build from source:

```bash
go install github.com/SUSE/bedrock-toolkit/cmd/bedrock@latest
go install github.com/SUSE/bedrock-toolkit/cmd/bedrock-admin@latest
go install github.com/SUSE/bedrock-toolkit/cmd/bedrock-fleet@latest
```

A `bedrock-admin` built by `go install` has no monthly Lambda inside, because the Lambda package is
generated at build time and not committed. `plan` then reports Step 1.4 as a conflict ("this
bedrock-admin build has no Lambda code"). Use a release binary, or clone the repository and run
`make build`.

</details>

## Quick start

Admin, once per account ([admin guide](admin-guide.md)):

```bash
bedrock-admin configure sso --start-url https://example.awsapps.com/start --sso-region us-east-1   # create your SSO profile
bedrock-admin configure              # write bedrock.yaml
bedrock-admin doctor                 # check your credentials and permissions
#   ...add users under users: in bedrock.yaml
bedrock-admin plan                   # see what will change
bedrock-admin apply                  # set up the account and the users
```

Each user, after the admin has onboarded them ([user guide](user-guide.md)):

```bash
bedrock configure sso ... && bedrock setup --id <id>   # the commands your admin sent: sign in, write the bedrock profile, check it
bedrock login                        # when the SSO session expired (nothing with an IAM user access key)
bedrock claude                       # test Claude Code, print its settings
bedrock usage                        # this month's spend against your budget, per day and per model
bedrock models                       # the models you may use
```

## Commands

`bedrock-admin`, for the account admin:

| Command | What it does |
| --- | --- |
| `login` | Signs in again to the admin's SSO profile in the browser, like `aws sso login` |
| `whoami` | Shows the admin profile's account and identity, and warns when it is not bedrock.yaml's account |
| `configure` | Writes the settings part of `bedrock.yaml`, by asking or from flags; `configure sso` creates the admin's SSO profile, like `aws configure sso` |
| `doctor` | Checks the admin's credentials, permissions, account setup, cost export data and models |
| `models` | Lists the region's inference profiles, the IDs `models:` takes. `--filter` narrows the list; REGIONS shows where each allowed model sends requests |
| `plan` | Shows what `apply` would change. Read-only; exits 2 when there are changes |
| `apply` | Makes the account and the users match `bedrock.yaml`. Removals need `--yes` |
| `export` | Prints the current account, including its users, as a `bedrock.yaml` |
| `setups` | Every setup (id) in the account, with users, last use and spend; flags idle ones |
| `pause` | Pauses a user by hand, until `unpause`. The monthly Lambda leaves it in place |
| `unpause` | Restores a paused user's access |
| `usage` | Spend per user (or per product or day with `--by`), and spend outside personal roles. Exits 2 when it finds untracked spend |
| `users` | Who is onboarded, who has run `bedrock setup`, and who is paused |
| `uninstall` | Removes the account setup. Refuses while users remain |
| `move` | Replaces another setup in the account with this one: offboards its users and uninstalls it |
| `block` | Blocks model calls outside personal roles: `policy` writes the policy and instructions for your AWS Organizations admin, who runs `apply`; `status` shows which permission sets carry the deny |

`bedrock-fleet`, for the central admin who collects every setup's reports, and the admins who read some of them ([central admin guide](central-admin-guide.md)):

| Command | What it does |
| --- | --- |
| `init` | Creates the central report bucket that setups report to, and optionally the web app's event queue |
| `report` | Every setup's latest report, or users, spend per product, day, month, region, model or group, also as CSV or Markdown to share |
| `show` | One setup: its configuration, usage and users |
| `group` | Groups of setups whose admins may read them, read-only, through an S3 access point (`add`, `remove`, `list`, `show`, `use`) |
| `account` | Account admins: the IAM roles that see an account, or one of its setups, in the web app (`set`, `remove`, `list`) |
| `web` | `web login` signs in to the fleet web app with your AWS identity and opens it in the browser |

`bedrock`, for users:

| Command | What it does |
| --- | --- |
| `configure` | Create the profile you sign in with, once: `configure sso` (SSO, like `aws configure sso`) or `configure access-key` (an IAM user's access key) |
| `login` | Sign in again to your AWS SSO profile using a browser |
| `whoami` | Show the account and identity a profile signs in as |
| `setup` | Writes the `bedrock` profile for your personal role in `~/.aws/config`, then runs `doctor` |
| `doctor` | Checks your sign-in (SSO or IAM user access key), the `bedrock` profile, your personal role and test calls to the built-in models |
| `claude` | Tests Claude Code with the `bedrock` profile and prints the settings to use. Changes no Claude settings |
| `usage` | Shows this month's spend against your budget, whether you are paused, and spend per day and per model |
| `web` | `web login` signs in to your organization's fleet web app with your personal role, and opens My usage |
| `models` | Lists the models you may use in your profile's region |

The CLIs exit with 0 when everything is fine, 1 on an error, and 2 when they ran but found a
problem. Run `<command> --help` for the flags.

## Documents

| You are | Read |
| --- | --- |
| A user who wants to use the Bedrock inference provider in code agents | [User guide](user-guide.md) |
| The admin of an AWS account: you set up the account and manage users | [Admin guide](admin-guide.md) |
| A central admin following many teams' setups through one report bucket | [Central admin guide](central-admin-guide.md) |
| The admin of a team of setups, reading their reports through a fleet group | [For a group's admin](central-admin-guide.md#for-a-groups-admin) |
| Running the fleet web app: a dashboard of spend, trends, forecasts and models, and the fleet report, for admins and Bedrock users, who sign in with their AWS credentials | [Fleet web app guide](fleet-web-guide.md) |
| Reviewing how and why this solution works | [Design](design.md) |
| Building, testing, or releasing the CLIs | [CONTRIBUTING.md](CONTRIBUTING.md) |
| Running the end-to-end tests | [tests/e2e/README.md](tests/e2e/README.md) |

## Repository layout

| Path | Contents |
| --- | --- |
| `cmd/bedrock-admin`, `cmd/bedrock` | The two CLIs |
| `cmd/monthly-unpause` | The monthly Lambda, embedded in `bedrock-admin` at build time |
| `internal/` | Shared packages: config, account setup, users, pausing, usage, web search |
| `tests/e2e` | Robot Framework end-to-end suites and their container runner |
| `models.toml` | The baseline models, built into both CLIs: `configure` puts them in a new `bedrock.yaml`, and a set `models:` always allows them too |
| `install.sh` | The release installer |

## License

[Apache License 2.0](LICENSE)
