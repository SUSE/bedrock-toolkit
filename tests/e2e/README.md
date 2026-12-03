# End-to-end tests

Robot Framework suites that run the real `bedrock-admin`, `bedrock-fleet` and `bedrock` binaries (built for Linux)
against a real AWS account, in a container, and the `bedrock-fleet-web` web app in a browser against a
fake S3. They cover only what needs real binaries and real
AWS. Config validation, flags, the `plan` diff, the Parquet reader and report formatting are
covered by the Go unit tests (`go test ./...`).

The suites are run by hand, not in CI. Run the fast suites before merging a change that touches AWS
behavior, and `user-access` and `billing` before a release.

## Contents

- [Running](#running)
- [Suites](#suites)
- [Safety](#safety)
- [`web-preview`](#web-preview)
- [`billing`: phased](#billing-phased)

## Running

You need Docker (or `E2E_RUNTIME=podman`). Go is optional: without it, the CLIs are built in a
`golang` container.

```bash
cd tests/e2e
./run.sh cli                 # no AWS: smoke test of the built binaries
./run.sh web                 # no AWS: the web app in headless Chromium, on a fake S3 and a fake STS
./run.sh web-preview         # no AWS: the same app and data to click through (below)
cp config/example.py config/$USER.py   # then fill it in
bedrock-admin login --profile <ADMIN_PROFILE>
./run.sh account             # or users, user-access, iam-user, usage
./run.sh fast                # every AWS suite but billing and web-search
./run.sh web-search          # opt-in: REGION us-east-1, eu-west-1 or ap-northeast-1
./run.sh users --test "Pause*"     # any robot option works after the suite
./run.sh shell               # a shell in the container
```

Reports go to `results/<suite>-<UTC time>/report.html`, and `results/latest` points to the newest.
`~/.aws` is mounted, so the container shares your SSO sign-in. The user CLI writes to a copy of your AWS config in the run's
directory, never to `~/.aws/config`.

Every suite except `cli` and `web` applies its own setup, with id `e2e<run id>` (6 hex digits), next to any
other setup in the account: its own deny policy, budget actions role, monthly Lambda and schedule,
cost export and bucket `bedrock-cur-<account>-<id>`, and personal roles `bedrock-user-<id>-<name>`.
At the end it removes its users and uninstalls the setup with `--delete-data`. `KEEP_SETUP = True`
leaves it in place to look at after a failure. A run stops at its start when apply shows a conflict.

## Suites

| Suite | Needs | Covers |
| --- | --- | --- |
| `cli` | nothing | The built binaries run. `configure` writes a file that `plan` loads, and plan then stops at the missing credentials. |
| `account` | admin | `apply` creates Steps 1.1–1.8 and a second `apply` changes nothing. `plan` names exactly the missing or drifted piece and `apply` fixes it. `block policy` writes the file for the org admin and `block status` shows the admin permission set exempt (and `BLOCK_TEST_PERMISSION_SET` carrying the deny, when set). `doctor`. `models` shows regions only for allowed models. `export` round trip. Central reporting (`bedrock-fleet`): `fleet init` creates the report bucket (with `--accounts`, so no Organizations permission is needed), finds it again by its tag without `--bucket` (run with `-f`, so the region comes from the run's file), and refuses the cost export bucket; `apply`, the Lambda's daily run and `uninstall` write the report (listing every onboarded user, as `include_emails` is on by default), the daily run also the setup's usage, `fleet report` (and `--by product`) and `fleet show` show them, and removing `report:` keeps the daily schedule. Fleet groups: `fleet group add` creates the group's access point (and `fleet init` then has no changes), a reader role (`bedrock-e2e-reader-<run>`) saves it with `fleet group use`, `fleet report` shows only the group's setup and `fleet show` reads it through the access point, a read of another setup through the access point is denied, and `fleet group remove` deletes the access point. The role and any access point are deleted at the end. Fleet web app: `fleet init --events` creates the tagged queue and its DLQ, `bedrock-fleet-web` (run locally with SQLite and the dev sign-in) finds the queue, shows a new report from its S3 event, and falls back to pull (dropping a removed report by the next pull) after `--events=false` deletes the queue; the queues are deleted at the end. A personal role without the id tag is left alone. A second setup (another id) in the same account: its own resources, the same person a user of both, the Lambda and `uninstall` touching only their own id, `export` asking for `--id`. `move --from` another id offboards its users, uninstalls it, leaves this id alone and marks its report `moved`. A setup with `cost_export.shared_with` makes no export or bucket, writes its reader marker `bedrock-admin/readers/<id>`, plans them as `shared with`, and appears under `bedrock-admin setups` as `read by <sharer>`; uninstalling the owner re-checks readers at apply time, keeps them and hands the sharer the id tag (so its next `plan` shows `owned (handed over from <owner>)`), and the sharer's `uninstall --delete-data` removes them. `uninstall` refuses while users remain, keeps the bucket, and `--delete-data` removes it. The report bucket is deleted at the end. |
| `users` | admin | Onboarding (role, budget, alerts, pause action), changes in place, and drift. A user's own `product:` retags only their role. Removing a user needs `--yes`, and `--no-delete` skips it. Pause and unpause by hand. `users` shows pause states and "never" for roles nobody used. `apply` and the monthly Lambda leave a manual pause in place. Off for the month. The Lambda re-arms users and saves the snapshot, with each role's product tag. |
| `user-access` | admin, SSO | `bedrock setup`, calls through the personal role, a baseline model `models:` doesn't list allowed, an unlisted model denied (`models:` allow-list), `bedrock doctor`, `bedrock usage` (with the daily usage file the Lambda writes, and "no daily usage yet" for a month without one), `bedrock models`, direct SSO calls denied (`bedrock-admin block`), and a manual pause seen from the user's side. |
| `iam-user` | admin | A user with an IAM user's access key instead of SSO: apply tags the IAM user `owner`, `product` and `bedrock-admin:id`, attaches the Step 1.9 policy and adds it to the pause action; `bedrock setup --source-profile` reads the email from the tag and writes a working profile; direct calls with the key denied, even when the key has its own Bedrock Allow (`AmazonBedrockFullAccess`); a pause denies the key and the personal role, despite that Allow, and unpause lifts it; removing `iam_user` releases the IAM user. The run creates and deletes its own IAM user. |
| `usage` | admin | `usage` on fixture cost export files and a snapshot uploaded to the setup's bucket: totals, tracked and untracked spend, a past month from its snapshot, `--months`, and one person. The Lambda's daily run writes each user's usage file from the fixture, a personal role reads its own file but not another's and gets "not found" for its own missing file, and offboarding deletes the user's files. |
| `web-search` | admin; SSO optional | Opt-in. Turning `web_search` on creates the setup's gateway `bedrock-web-search-<id>` and its role, and gives a personal role the gateway rights; the role can search, the pause denies it and unpause restores it. With SSO: `bedrock doctor`'s web search check, and the MCP server `bedrock claude` prints, run through `uvx mcp-proxy-for-aws`, and for a profile in another region, the same gateway with its region. Turning it off removes the rights, the gateway and its role. Needs REGION `us-east-1`, `eu-west-1` or `ap-northeast-1`; a run costs a few cents. |
| `web` | nothing | The web app in headless Chromium (Playwright), in its own image (`Dockerfile.web`). `bedrock-fleet-web serve` reads a moto S3 bucket seeded with a year of reports, usage (regions, models) and three groups (`lib/FleetWeb.py`), stores it in SQLite and signs in with the dev sign-in; a global admin, a `platform-team` group admin, an account admin of `777788889999` (`_accounts/`) and the admin of the setup `444455556666/eu` alone are four instances; the account admin sees only their account's setups and users, without the groups, access and sign-ins pages, and the setup's admin never the account's other setup `euold` (404, a 400 in a filter, absent from search). Signed-out requests redirect to the sign-in; the dashboard's cards and charts (including **By setup**), each card opening its page and filter (active users, users paused or near their limit by share used, stale setups, setups by forecast; a group admin's near-limit users only from their accounts); Spend over time (`/spend`, **Spend** in the sidebar) drawing its chart over the table, switching between days and months, with `/days` and `/months` redirecting to it and the dashboard's trend chart linking to it; the charts' tables and the day and month views newest first (the ranking's periods newest first, its model column on one line); comparing two months; filters kept in the URL; a setup's page (including shared cost export `read by` / `shared with` and `-`/`_` setup ID display); `/users` listing all in-scope users by default; the regions and models pages; removed setups kept hidden (the filters' empty choices all read "All"); no download or Show buttons, and `format=csv` following the filters; the dark theme remembered; the sidebar collapsing to an icon rail kept across pages, filtered sidebar counts (`Setups`, `Groups`, `Users`), and the account area's "Updated" line on one row and its menu (opening beside the rail, Esc closing it and returning the focus; theme light, dark and system, Docs, Sign out); view-as group admin preview and compact IAM principal chips; on every page, notes only in the shared notice component under the filters (with a role and an icon, no footnotes), and column help in header tooltips shown on keyboard focus within the window; on every page in both themes, filter controls of one height on one bottom edge (within 1px) and every button's text at WCAG AA contrast (4.5:1); clicking column headers sorts a report page by that column (largest spend first, text A to Z, a second click flips it), kept in the URL, the filters and `format=csv`, and the dashboard's table sorting in the page; filters applying on change with no Show button, picked from lists of the admin's accounts, setup IDs (following the account), products and months; the SUSE logo's dark-background variant in the sidebar and the variant for the theme on the signed-out page, with the light one as the favicon; the top bar's search (Ctrl+K opens it, Enter opens a user's result with their row shown, Esc closes it, a group admin finding nothing in another group) and Needs attention (the bell's count adding up its lines, each opening its filtered rows, a group admin seeing only their own) and scope chip; the Sign-ins page's filters (event, role, person, dates) picked from the log and kept in the URL, its pages of 100 (with a refused sign-in shown as `denied`), and the access page's per-person last sign-in linking to that person's sign-ins; the group admin seeing only their group's setups, another account refused, no Group filter (they have one group) and no Access or Sign-ins; sign out dropping the session. Every test fails on a browser console error, so a CSP violation or a chart error fails it. Screenshots are in the report. The AWS sign-in tests sign in for real instead, against a fake STS that `lib/FleetWeb.py` starts (it answers `GetCallerIdentity` with the ARN of the access key that signed the request, from `STS_KEYS`, without checking the signature, which the Go unit tests do; the app is pointed at it with `BEDROCK_FLEET_STS_ENDPOINT`): `bedrock-fleet web login --no-browser` signs in as a global, group, account and setup admin, a Bedrock user and a role with no access, and a new browser opens the printed link, each getting its scope (the last a "No access" page); the link works once (a second use is a 400); a key the fake STS doesn't know is refused with a message naming STS; and a Bedrock user's My usage shows only the user's own spend, limit, status and models, with the admin pages redirecting to it and the API answering 403. |
| `billing` | admin | Everything that waits for AWS billing, in phases (below), and the "called from region" of cross-region inference in the cost export. |

## Safety

- Each run is its own setup (`id: e2e<run id>`, users `e2e<run id>-*`). `apply`, `uninstall` and
  the setup's monthly Lambda only touch resources of their own id, so a run can't change a real
  setup or its users in the same account. The `usage` suite uses id `usage` (the fixtures' personal
  roles are `bedrock-user-usage-*`), so don't run two `usage` runs at once in one account.
- Org-level settings are shared: the cost allocation tag activation and the `bedrock-admin block` permission set
  policies. The suites only read them.
- Use a dedicated test account anyway if you can.
- Every suite except `cli` and `web` creates real AWS resources, and `user-access`, `iam-user` and `billing` make paid
  model calls. A full `billing` run costs about $4.

## `web-preview`

`./run.sh web-preview` starts the `web` suite's fake bucket and four app instances in the web image
and keeps them running until Ctrl-C:

- global admin: <http://127.0.0.1:8088/>
- group admin of `platform-team`: <http://localhost:8089/>
- Bedrock user `dev-user02@example.com`, My usage only: <http://127.0.0.1:8090/me>
- paused Bedrock user `dev-user01@example.com`: <http://127.0.0.1:8091/me>

Each instance has its own session cookie (named after its port), so they don't mix in one browser:
switch role by switching tab. The dev sign-in signs you in at once, so Sign out only shows the signed-out page.
The ports are published on the host's loopback only.

## `billing`: phased

AWS Budgets updates spend about three times a day, and the cost export lags up to 24 h. So the
suite runs in phases that hand over through `results/billing/<run id>.json`:

```bash
./run.sh billing --include phase1    # any time: 4 users with a $1 limit; a, b, d spend $1.20, c $0.10
./run.sh billing --include phase2    # 12+ h later: a, b, d paused; unpause d (off); b's limit and
                                     # pause_at_percent; the monthly Lambda re-arms a and d
./run.sh billing --include phase3    # 24+ h after phase 1: a and d paused again; usage matches
                                     # the spend; untracked caller listed; cleanup
./run.sh billing --include manual    # after phase 2, with NOTIFY_EMAIL: asks whether the email arrived
./run.sh billing --include region1   # any time, a setup of its own: one user calls a cross-region
                                     # profile from REGION and a second region (~$0.15)
./run.sh billing --include region2   # 24+ h later: usage --by region bills each call to the region it
                                     # was sent to, and only those two; cleanup
```

Too early, or billing not caught up yet: the tests are skipped with "retry after <time>". 48 h after
phase 1 with no result, they fail. Later phases pick the newest unfinished run of their pair (phases 1-3, or region1 and region2), and
`--variable RUN_ID:<id>` picks another.

Test users spend through their own personal role. A test-only trust statement lets the admin
profile assume the role with session name `<email>`, so the spend is attributed exactly as for a
real user. Without it, only the runner's own SSO login could assume a role.
