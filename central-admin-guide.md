# Amazon Bedrock: central admin guide

For the one person who follows many Bedrock setups (several teams, accounts or ids) and wants to see
how far each one is: how many users are onboarded, have set up, are paused, and what they spent.
Admins of a single setup don't need this guide; see the [admin guide](admin-guide.md). Admins of a
team of setups (a group) read [For a group's admin](#for-a-groups-admin).

## Contents

- [How it works](#how-it-works)
- [What you need](#what-you-need)
- [1. Create the report bucket](#1-create-the-report-bucket)
- [2. Ask the teams to report](#2-ask-the-teams-to-report)
- [3. Read the reports](#3-read-the-reports)
- [4. Let team admins read their teams: groups](#4-let-team-admins-read-their-teams-groups)
- [For a group's admin](#for-a-groups-admin)
- [What a report holds](#what-a-report-holds)
- [Who can do what](#who-can-do-what)
- [Add or remove accounts](#add-or-remove-accounts)
- [Stop collecting](#stop-collecting)
- [Cheat sheet](#cheat-sheet)

## How it works

You own one S3 bucket. Each setup whose `bedrock.yaml` has a `report:` section writes a short JSON
report to it, under its own account ID, with the setup admin's or its Lambda's own credentials:

- on every `bedrock-admin apply` that had no failures;
- daily at 07:00 UTC, from the setup's monthly Lambda (schedule `bedrock-daily-<id>`), with the
  setup's daily usage per product (`<account>/<id>/usage/YYYY-MM.json`, from v1.2.0);
- once more on `bedrock-admin uninstall`, marked `uninstalled`, or on `bedrock-admin move`, marked
  `moved` (STATUS `moved to <new id>`). Uninstalled and moved setups stay in the setup table until
  the end of the month they last reported, then are hidden (a note says how many); `--all` shows
  them. They're never in the totals, and `--by product|day|month` still count their months.

A setup can write only its own account's reports, and can't read the bucket: its admin sees their
own setup with `bedrock-admin usage`, or you make a group of their account. An admin of a team of setups can read that team's reports, read-only, once you put the
setups in a [group](#4-let-team-admins-read-their-teams-groups). You read everything. You need no
access to the teams' accounts. No shared bucket, organization or vendor is built in: the bucket is in your
account, and you choose who may write to it.

## What you need

- `bedrock-fleet`, installed like the other CLIs (`install.sh ... | sh -s -- bedrock-fleet`; see the
  [README](README.md#install)). It needs no `bedrock.yaml`; if you are also a team admin,
  `-f bedrock.yaml` lends it the file's `profile:`, and its `region:` when the profile has none.
  These commands used to be under `bedrock-admin`, which no longer has them.
- A profile of the account that should hold the bucket (`--profile`, or `AWS_PROFILE`, or the
  default profile, as for every `bedrock-admin` command), with rights to create and configure an S3
  bucket (`s3:CreateBucket`, `s3:PutBucketPolicy`, `s3:PutBucketVersioning`,
  `s3:PutEncryptionConfiguration`, `s3:PutBucketOwnershipControls`, `s3:PutBucketPublicAccessBlock`,
  `s3:PutBucketTagging` and the matching reads), to list and read objects, and
  `s3:ListAllMyBuckets` to find the bucket again without `--bucket`. For groups, also
  `s3:PutObject` and `s3:DeleteObject` on `_groups/*`, and `s3:CreateAccessPoint`,
  `s3:GetAccessPoint`, `s3:DeleteAccessPoint`, `s3:ListAccessPoints`, `s3:GetAccessPointPolicy`,
  `s3:PutAccessPointPolicy` and `s3:DeleteAccessPointPolicy` on the account's access points.
  For the web app's events (`--events`), also `s3:GetBucketNotification` and
  `s3:PutBucketNotification` on the bucket, and `sqs:CreateQueue`, `sqs:GetQueueUrl`,
  `sqs:GetQueueAttributes`, `sqs:SetQueueAttributes`, `sqs:ListQueueTags`, `sqs:TagQueue` and
  `sqs:DeleteQueue` on `bedrock-events-*`. Without them, a plain `fleet init` skips the queue.
- Who may report: your AWS organization (found with `organizations:DescribeOrganization`, or pass
  `--org-id o-...`), or a list of account IDs (`--accounts`).

## 1. Create the report bucket

```bash
bedrock-fleet init
```

It creates `bedrock-reports-<account ID>` in the profile's region (else the `-f` file's).
`--bucket NAME` picks another name (S3 bucket names are global, so `fleet init` stops if the name is
taken), and `--region` another region. After that, every `fleet` command finds the bucket by itself.

It shows what it will do and asks first (`--yes` skips the question, `--dry-run` only shows):

```text
Central report bucket s3://bedrock-reports-999999999999 in us-east-1 (account 999999999999), written by accounts of organization o-abc123def4

Account setup
+ bucket bedrock-reports-999999999999       create in us-east-1
+ settings of bedrock-reports-999999999999  block public access, bucket owner owns objects, versioning, SSE-S3, tag bedrock-admin:report-bucket
+ policy of bedrock-reports-999999999999    set

Plan: 3 to create.
Make these changes? (y/N): y
...

Admins of the setups add this to their bedrock.yaml, then run bedrock-admin apply:

  report:
    bucket: bedrock-reports-999999999999
    region: us-east-1

(their reports list each user's email; add include_emails: false under it to send counts only)
```

<details>
<summary>Details</summary>

- The bucket: public access blocked, objects owned by the bucket owner (ACLs off), versioning on,
  default encryption SSE-S3, and the tag `bedrock-admin:report-bucket=true` (other tags are kept). Versioning keeps every report; nothing expires. Delete old versions
  yourself if you want to.
- The bucket policy allows `s3:PutObject` on `<bucket>/${aws:PrincipalAccount}/*` to principals of
  the organization (`aws:PrincipalOrgID`) or of the listed accounts, and no reads: a setup's admin
  uses `bedrock-admin usage` for their own setup, and you can make a group of their account for a
  fleet view. It delegates `s3:GetObject` and `s3:ListBucket` to your account's access points
  (`s3:DataAccessPointAccount`), whose policies let each group's readers read only the group's
  setups, and denies any request without TLS. Nothing else is allowed to other accounts.
- With groups, it checks each group's access point and policy against `_groups/<group>.json`, puts
  back what changed, and deletes `bedrock-*` access points of the bucket that have no group. A
  group file it can't read is listed as a problem and its access point is left alone.
- An existing bucket's own region is always used; `--region` matters only when creating one.
- With an existing bucket, `fleet init` checks it is in your account, and fixes settings, the tag
  or the policy changed by hand. Run it again any time; with nothing to fix it shows `No changes.`
- It refuses a setup's own cost export bucket (tagged `bedrock-admin:id`): keep reports apart.
- `--org-id` and `--accounts` can't be combined.
- `--events` is for the [fleet web app](fleet-web-guide.md): see
  [Send the bucket's events to the web app](#send-the-buckets-events-to-the-web-app).

</details>

## 2. Ask the teams to report

Send each team's admin the `report:` section `fleet init` printed. They add it to `bedrock.yaml` (or
pass `--report-bucket` and `--report-region` to `bedrock-admin configure`) and run `bedrock-admin apply`:

```yaml
report:
  bucket: bedrock-reports-999999999999
  region: us-east-1        # the bucket's region
  # include_emails: false  # send counts only, no user's email
```

`apply` sends the first report at once and creates the daily schedule. By default each report lists
the setup's onboarded users: email, kind, product, set up and paused. Those emails leave the team's
account for your bucket; a team that doesn't want that sets `include_emails: false` and applies, and
its reports carry counts only. It's the team's choice. A setup that applied with an older
`bedrock-admin` sends emails once its admin upgrades and runs `apply` (`plan` shows
`update the central report settings: now with users' emails`), unless its file says
`include_emails: false`.

## 3. Read the reports

```bash
bedrock-fleet report
```

Without `--bucket`, `fleet report` (and a later `fleet init`) finds the bucket `fleet init` tagged
in the profile's account, in its own region, and prints `Using report bucket
bedrock-reports-999999999999 in us-east-1.` With several tagged buckets it lists them and asks for
`--bucket`.

```text
October 2026 so far: day 21 of 31
  Spend   $469.40 tracked, forecast $692.90 by the end of the month; Sep 1-21: $401.00 (+17.1%), all of September: $588.20
  Users   10 active (9 in September), 37 onboarded, 2 near their limit, 1 paused
  Setups  2 installed in 2 accounts, called from 3 regions

ACCOUNT       ID       REGION     VERSION  PRODUCTS             ONBOARDED  SET UP  PAUSED  ACTIVE  SPEND (USD)  FORECAST (USD)  VS SEP  MONTH    REPORTED  STATUS
111111111111  bedrock  us-east-1  v1.2.0   harvester, longhorn  25         10      0       8/25    412.30       608.60          +21.4%  2026-10  3h ago    active
222222222222  bedrock  eu-west-1  v1.2.0   rancher              12         3       1       2/12    57.10        84.30           -6.0%   2026-10  5h ago    active

PRODUCT    SETUPS  ONBOARDED  SET UP  PAUSED  SPEND (USD)
longhorn   1       22         8       0       380.00
rancher    1       12         3       1       57.10
harvester  1       3          2       0       32.30

2 installed setups: 37 onboarded, 13 set up, 1 paused; $469.40 this month.
ACTIVE: users who spent at least $0.01 this month, of those onboarded; - when the setup sends no daily usage yet.
SPEND: tracked spend of the setup's personal roles, from its daily usage.
FORECAST: this month's tracked spend at the pace of its complete days, from the daily usage.
VS SEP: tracked spend so far against the same days of September 2026.
```

The summary comes first: the month's tracked spend so far (from the setups' daily usage), the
forecast for the end of the month at the pace of the complete days, and the month before through
the same day (and in full); the active users against the month before, and the onboarded, near
their limit and paused users; the installed setups, the accounts, the regions their users called
from, and the setups that are stale (no report for over a day) or send no daily usage.

Then one line per setup (account and id), its latest report. `FORECAST` is its own end-of-month
pace and `VS` its change against the month before, through the same day; `--compare YYYY-MM` picks
another month. A setup without a report for over a day shows `stale` as its `STATUS`. `PRODUCTS` lists the setup's `product:`
first, then the other products its users have (a user's own `product:` overrides the setup's). The
`PRODUCT` table and the totals count `active` setups only, and spend only of reports from this
month. `SPEND` is the tracked spend of the setup's own personal roles, from its daily usage. A
setup without daily usage of the report's month, or whose daily run last wrote it (`updated_at`)
more than 2 days before the report, shows its users' budgets' spend instead, and the
note below the table names it. Budgets filter by the user's email only, so a person in two setups
of one account (for example while moving to a new id) counts in both. A report from a version before v1.2.0 has no products and shows `-` until the team applies
with a newer one. `--json` prints the full reports, with emails where sent.

Objects that aren't valid reports, or whose content doesn't match their key, are listed as problems.

When the profile may list the organization's accounts (the management account or a delegated
administrator), a `NAME` column shows each account's name first, and `--json` adds them as
`account_names`. Without that permission the column is left out.

A setup whose users have product `bedrock`, the old default of `configure`, is listed below the
tables (also with `--by`): ask that team to set `product:` to their team or product and apply.

A `REPORTED` older than a day (`stale`) means the setup's Lambda didn't run or couldn't write: ask
the team to run `bedrock-admin doctor` and `apply`.

`daily run stopped` as the `STATUS` means the setup's daily usage file hasn't been rewritten for
over 2 days, while its report is newer. A manual `bedrock-admin apply` refreshes the report, not the
usage, so a setup can look active while its Lambda has stopped. The note below the table says since
when, and which report came from `apply`. Ask the team to check the errors of the setup's daily-run
Lambda in that account, in the CloudWatch log group the note names
(`/aws/lambda/bedrock-monthly-unpause-<id>`): `bedrock-admin doctor` checks the Lambda's resources,
not its runs, so it can be all green while every run fails. See
[A daily run that fails](admin-guide.md#a-daily-run-that-fails) for the fix. `export stopped` means the Lambda runs, but the AWS cost export
it reads hasn't been written for over 2 days (or hasn't been written at all more than 2 days into the month): check the export in that account, also with
`bedrock-admin doctor`. Either way the setup's spend after that date is missing, and `--json` lists
it under `stopped`. A setup with little use isn't flagged: its last charge (`as_of`) can be weeks
old while its daily run still rewrites the file each day.

### One setup

`fleet show <account>/<id>` prints one setup in full: the configuration it reported (region,
version, products, models, web search, the default limit), the month's tracked spend with its
forecast and the month before through the same day, the spend per day with the running total beside
the month before's, per product, per region called from and per model, then its users with the
regions they called from, their budget's spend and limit, and their forecast:

```console
$ bedrock-fleet show 111111111111/bedrock
$ bedrock-fleet show 111111111111/bedrock --month 2026-09 --compare 2026-08 --json
```

`--month` shows an earlier month's usage; the configuration and users are always the latest
report's. It reads what `fleet report` reads, so a group admin can show their group's setups.

### Each account's users

The fleet view shows counts only, so it stays short however many users there are. `--by user` lists
the users of one account's `active` setups (repeat `--account` for more), one line per user, by
account, id and email; `--account` is required, so the whole fleet's emails never scroll past at
once. `--id` and `--product` narrow it further:

```text
$ bedrock-fleet report --by user --account 111111111111
ID       EMAIL              PRODUCT    KIND      SET UP  PAUSED  CALLED FROM             SPEND (USD)  LIMIT (USD)  FORECAST (USD)
bedrock  achen@example.com  longhorn   sso       yes     no      us-east-1,eu-central-1  41.20        100.00       60.80
bedrock  bkim@example.com   harvester  iam-user  no      no      -                       0.00         100.00       0.00
bedrock  cdiaz@example.com  longhorn   sso       no      yes     us-east-1               100.00       100.00       147.60
...

25 users.
CALLED FROM: the regions the user called models from this month, as billed (the daily report only), the most spend first.
SPEND is the user's budget's this month; FORECAST the end of the month at the pace so far.
```

`CALLED FROM` comes from the setup's cost export, so only the daily report has it (a report sent by
`apply` shows `-` until the next daily run). It is where the models were called, as billed: with
cross-region inference that is the region the user called, not where the model ran.

Setups that send counts only are listed after the table, grouped by why, with what to do: a setup
on `bedrock-admin` 1.6.0 or earlier lists users only with `include_emails: true`, so its admin
upgrades `bedrock-admin` and runs `bedrock-admin apply` (later releases list users by default); a
setup whose `bedrock.yaml` sets `include_emails: false` opted out, and only its admin can change
that. The web app shows one notice
per reason, with the setups behind a disclosure. `--json` prints the same as `users` (and
`not_listed`); `--json` without `--by` has every report's `people`, for scripts. `--by user` can't
be used with `--format`: csv and `markdown` never list users or emails, as they are for sharing.

### Each team's active usage

`--by product` sums the setups' daily usage per product: how many of each team's users were active
(spent at least $0.01) this month and their tracked spend. `--by day` shows the fleet per day. Both
take `--product` to keep one team, and `--month YYYY-MM` for an earlier month:

```text
$ bedrock-fleet report --by product
Fleet usage in October 2026 (2 setups, AWS billing data up to Oct 21 05:00 UTC)
PRODUCT    SETUPS  ACTIVE  SPEND (USD)
longhorn        1    6/22       380.00  ████████████████████████
rancher         1    2/12        57.10  ███▋
harvester       1     2/3        32.30  ██
total           2   10/37       469.40
ACTIVE: users who spent at least $0.01 in the month, of those onboarded. SPEND is tracked spend of personal roles.

$ bedrock-fleet report --by day --product longhorn
Fleet usage in October 2026, product longhorn (2 setups, AWS billing data up to Oct 21 05:00 UTC)
DATE        ACTIVE  SPEND (USD)
2026-10-01       3        12.40   ███████▊
...
2026-10-20       5        38.10   ████████████████████████
2026-10-21       0         0.00*
ACTIVE: users who spent at least $0.01 that day. SPEND is tracked spend of personal roles.
* still being billed: AWS adds spend up to a day late.
```

`--by day` also shows the running total (`CUMULATIVE`) and the forecast for the end of the month.

`--by month` shows the trend: one row per month, the last 6 by default (`--months N`, up to 24),
ending this month or at `--month`. It also takes `--product`:

```text
$ bedrock-fleet report --by month --months 3
Fleet usage per month

MONTH    SETUPS  ACTIVE  SPEND (USD)
2026-09       0       -        0.00
2026-10       2   10/37      469.40   ████████████████████████
2026-11       2    3/37       41.20*  ██

ACTIVE: users who spent at least $0.01 in the month, of those onboarded; - when no setup sent daily usage that month.
SPEND is tracked spend of personal roles. Setups send daily usage from v1.2.0 on.
* this month, still being billed.
```

Months before a setup ran v1.2.0 have no daily usage, so they show `-`.

The numbers come from the setups' daily usage, like `SPEND` in the setup table. Setups that send no daily usage (before v1.2.0, or not applied since)
are listed below the table; uninstalled setups count for the months they sent. `--json` prints the
same.

### Regions and models

`--by region` splits the spend by the region the models were called from, as billed, and `--by
model` by model; both take `--product` and `--month`. `--by model` ranks the models by spend this
month; with `--months N` it shows each model's rank in each of the last N months and how it moved
(`up 2`, `down 1`, `same`, `new`, `gone`), to see which models the teams move to:

```console
$ bedrock-fleet report --by region
$ bedrock-fleet report --by model --months 6 --product longhorn
```

`--call-region REGION` keeps only the spend called from that region in `--by setup`, `product`,
`day`, `month` and `region` (`unknown` is usage recorded before setups split it by region). It
can't be used with `--by model`: the usage files have no split by both.

### Compare months

`--compare YYYY-MM` adds an earlier month to `--by setup`, `product`, `day`, `region`, `model` and
`group` (`--by setup` and `group` compare with the month before by default). When the month is the
current one, the compare month is cut to the same day (`SEP 1-21`), so a month so far is compared
with the same days and not with a whole month; a past month is compared with the whole compare
month. The change is the tracked spend's; active users are always the whole month's:

```console
$ bedrock-fleet report --by product --compare 2026-09
$ bedrock-fleet report --by day --month 2026-09 --compare 2026-08
```

### Some setups

`--account` and `--id` keep only the setups in that account or with that id, in every view (repeat
them for more; with both, a setup must match both). Both `--id` (and `--from` on `fleet` commands)
and report output accept a setup's id with or without `-`/`_` separators (see
[Choosing an id](admin-guide.md#choosing-an-id)): reports show the setup's `display_id` when
present and fall back to its canonical id, and `fleet report` warns if two report files share the
same canonical id. The text tables of setups and users leave out
a column the filter fixes to one value: `ACCOUNT` and `NAME` with one `--account`, `ID` with one
`--id`, and `PRODUCT` with `--by user --product`; csv and `markdown` keep every column, as they are
read without the command. An account or id no setup has is an error that lists the known ones:

```console
$ bedrock-fleet report --id mlm1 --id mlm2 --by day
$ bedrock-fleet report --account 111122223333 --by month
```

### Order the setups

The setup table puts the highest spend first, then orders ties by account and id. `--sort set-up` or
`--sort onboarded` orders by those user counts instead, and `--sort forecast` by the end-of-month
forecast (setups without daily usage last); only without `--by` or with `--by setup`:

```console
$ bedrock-fleet report --sort onboarded
$ bedrock-fleet report --sort forecast
```

### Share a report

To paste a view into a spreadsheet, a wiki page or a chat, add `--format csv` or `--format markdown`
to any of the commands above:

```console
$ bedrock-fleet report --by product --format markdown > usage.md
$ bedrock-fleet report --by month --months 12 --format csv > months.csv
```

Both print plain numbers without bars: `ACTIVE` is split into `ACTIVE` and `ONBOARDED`, a `PARTIAL`
column (`yes`) replaces the `*`, and `REPORTED` is a UTC time. `csv` is the main table only, so a
spreadsheet opens it as is; `markdown` adds the title, the product totals and the notes. Neither
includes users' emails, unlike `--json`. `--format` can't be used with `--json`.

## 4. Let team admins read their teams: groups

A group is a set of setups, whole accounts or single setups (`account/id`), and the IAM roles or
users (its readers, in any account) that may read their reports, read-only, through an S3 access
point. They get no access to the setups' accounts, to other setups' reports, or to change anything.

```bash
bedrock-fleet group add team-a --member 111122223333 --member 444455556666/mlm1 --reader arn:aws:iam::444455556666:role/team-a-admin
```

```text
Fleet group team-a of s3://bedrock-reports-999999999999 in us-east-1 (account 999999999999)

Fleet groups
+ group file s3://bedrock-reports-999999999999/_groups/team-a.json  members: add 111122223333, 444455556666/mlm1, readers: add arn:aws:iam::444455556666:role/team-a-admin, access point arn:aws:s3:us-east-1:999999999999:accesspoint/bedrock-team-a
+ access point bedrock-team-a                                       on bucket bedrock-reports-999999999999, public access blocked
+ policy of bedrock-team-a                                          let the readers read the members' reports

Plan: 3 to create.
Make these changes? (y/N): y
...

The readers of group team-a (arn:aws:iam::444455556666:role/team-a-admin) allow these in their IAM policy:

  s3:GetObject on arn:aws:s3:us-east-1:999999999999:accesspoint/bedrock-team-a/object/*
  s3:ListBucket on arn:aws:s3:us-east-1:999999999999:accesspoint/bedrock-team-a

then run, once:

  bedrock-fleet group use arn:aws:s3:us-east-1:999999999999:accesspoint/bedrock-team-a

and see the group with bedrock-fleet report.
```

Send that to the readers. `fleet group add` on an existing group adds to it; `fleet group remove`
takes members or readers away, or deletes the group (its access point and file) when
given none of them. Both show the plan and ask first (`--yes`, `--dry-run`). A member account
covers every setup of the account, also later ones; `account/id` covers one, and `--member
account/id` accepts the setup id with or without `-`/`_` separators (stored in canonical form; see
[Choosing an id](admin-guide.md#choosing-an-id)). The readers are also
the group's admins in the [fleet web app](fleet-web-guide.md): they sign in there with
`bedrock-fleet web login <url>` as that role. A change to the readers applies to people signed in to
the app at its next sync.

```console
$ bedrock-fleet group add team-a --reader arn:aws:iam::444455556666:role/team-a-lead
$ bedrock-fleet group remove team-a --member 444455556666/mlm1
$ bedrock-fleet group remove team-a
$ bedrock-fleet group list
$ bedrock-fleet group show team-a
```

To see which groups exist, and what each sees:

```console
$ bedrock-fleet group list
$ bedrock-fleet report --by group
$ bedrock-fleet report --group team-a --by product
```

`--by group` shows one line per group: members, installed setups, onboarded and active users, and
this month's spend, tracked as in the setup table (a setup in two groups counts in both). `--group` shows any view as the group's
readers see it. Shell completion offers the groups for `--group`.

<details>
<summary>Details</summary>

- The group file `_groups/<group>.json` is the source of truth: name, members, readers and the
  access point ARN. Setups can't write under `_groups/`; `fleet report` skips it.
- The access point `bedrock-<group>` is in the bucket's account and region, with public access
  blocked. Its policy allows the readers `s3:GetObject` on the members' reports and daily usage
  (`<account>/*`, or `<account>/<id>.json` and `<account>/<id>/usage/*`) and on the group's own
  file, and `s3:ListBucket` of those prefixes only. It denies every other read and list through
  the access point, to anyone: a role of the bucket's own account, whose IAM policy alone would
  otherwise do, can't read past the group either. A group without readers keeps only the denials.
- Readers are checked: an IAM role or user ARN with a 12-digit account, no wildcards.
- Readers see the reports as sent, so the users' emails of setups that send them
  (`include_emails`). Tell the teams before you add readers.
- A group name is 1 to 40 lowercase letters, digits and single dashes, starting and ending with a
  letter or digit (the access point is `bedrock-<group>`).
- `fleet group add` needs a bucket whose policy delegates to access points: run `fleet init` once
  after upgrading `bedrock-admin`.

</details>

### Account admins

An account's own admin may want the fleet web app's view of their account: its setups, and their
users' spend, limits and status. Give them that without a group. The target is the account (every
setup in it, future ones too) or one setup in it, `<account-id>/<id>`, as for a group's members:

```bash
bedrock-fleet account set 111122223333 --role 'arn:aws:iam::111122223333:role/AWSReservedSSO_AdministratorAccess_*' --name team-a
bedrock-fleet account set 111122223333/dev --role arn:aws:iam::111122223333:role/dev-team
```

People using the account's `AWSReservedSSO_AdministratorAccess_…` role (its IAM Identity Center
permission set) then sign in to the [web app](fleet-web-guide.md) with
`bedrock-fleet web login <url>` as account admins of `111122223333`, and see nothing else; those
using `dev-team` see the setup `dev` and its users, and not the account's other setups. `--role` is
a role ARN of that account, whose name may hold `*`, or an IAM user ARN; repeat it for more.
`--remove-role` takes one away, and `--name` sets the name shown next to the account ID (the web
app's `account_names` setting wins over it).

```text
$ bedrock-fleet account list
ACCOUNT       NAME    ROLES                                                                        SETUPS
111122223333  team-a  arn:aws:iam::111122223333:role/AWSReservedSSO_AdministratorAccess_*  dev: arn:aws:iam::111122223333:role/dev-team
$ bedrock-fleet account remove 111122223333/dev
$ bedrock-fleet account remove 111122223333
```

Removing a setup keeps the account's other admins; removing the account removes them all. The
mapping is the file `_accounts/<account-id>.json` in the bucket, with the account's roles and a
`setups` map of each setup's, written by you only, like `_groups/`. Like a group's readers,
account admins see the users' emails of setups that send them (`include_emails`).

An account mapping grants access to the web app only, not to the CLI or to S3: it has no access
point and no readers. A setup's admin keeps using `bedrock-admin usage` in their own account, and
`bedrock-fleet report` stays for you and the readers of a group.

## For a group's admin

You follow a team's setups. The central admin added you as a reader of a group and gave you a
`bedrock-fleet group use` command. Install `bedrock-fleet` (`install.sh ... | sh -s -- bedrock-fleet`;
see the [README](README.md#install)). Allow your role or user, in your account's IAM, `s3:GetObject` on
`<access point ARN>/object/*` and `s3:ListBucket` on the access point ARN, then run, with your own
profile:

```bash
bedrock-fleet group use arn:aws:s3:us-east-1:999999999999:accesspoint/bedrock-team-a
```

It checks you may read the group and saves it in `~/.config/bedrock-admin/fleet-groups.json` as
your default. Then `fleet report` shows your group, with every view of
[3. Read the reports](#3-read-the-reports) (`--by user`, `--by product`, `--by day`,
`--by month`, `--account`, `--id`, `--sort`, `--format`, `--json`). With several groups:

```console
$ bedrock-fleet group list
$ bedrock-fleet report --group team-b
$ bedrock-fleet report --by group
$ bedrock-fleet group use team-b
```

`fleet group list` shows your saved groups, the default, and whether you may still read each;
`--group` shows another; `--by group` shows one line per saved group; `fleet group use <group>`
changes the default. You can't change a group: ask the central admin.

## What a report holds

`s3://<bucket>/<account>/<id>.json`, overwritten each time (versioning keeps the old ones):

| Field | |
| --- | --- |
| `account`, `id`, `region`, `version` | The setup and the `bedrock-admin` version that applied it |
| `product` | The setup's default `product:` |
| `status`, `source`, `reported_at` | `active`, `uninstalled` or `moved`; sent by `apply`, `lambda`, `uninstall` or `move`; when |
| `moved_to` | with `moved`: the id in the same account that replaced it |
| `defaults` | Default `limit_usd`, `pause_at_percent`, `alert_at_percent` |
| `models`, `web_search` | The setup's `models:` (empty: any Claude model) and whether web search is on |
| `users` | Counts: `onboarded`, `set_up`, `paused`, `iam_users` |
| `month`, `spend_usd` | This month's actual spend, summed over the users' budgets (lags up to a day). `fleet report --json` replaces it, and each product's, with the daily usage's tracked spend when the setup sent usage that month with a cost export at most 2 days older than the report, and adds `spend_from: usage` |
| `products` | Per product (each user's, else the setup's): `product`, `users` counts, `spend_usd` |
| `include_emails` | The setup's `include_emails` (missing from older versions' reports) |
| `people` | Unless `include_emails: false`: each user's `email`, `kind`, `product`, `set_up`, `paused` |
| `shared_with` | Optional: `cost_export.shared_with` when this setup reads another setup's cost export |
| `export_readers` | Optional: other live setups in the account reading this setup's cost export (filled by `apply`; the fleet web app also merges active `shared_with` reports in the same account) |

The daily usage, `s3://<bucket>/<account>/<id>/usage/YYYY-MM.json`, rewritten each day: `month`,
`as_of` (the hour of the newest charge), `updated_at` (when the daily run wrote the file),
`export_at` (when AWS last wrote the cost export it read), `days` (each day's `active_users`, `tracked_usd` and the same
per product) and `products` (each product's `active_users`, `onboarded` and `tracked_usd` in the
month). Unless the setup sets `include_emails: false`, it also has `people`: each user's personal
role name, which holds their name, with their spend per day and model, for the web app's
[My usage](fleet-web-guide.md#my-usage) page.

"Set up" means the user's personal role has been used (`bedrock setup` uses it); AWS updates this
with up to about 4 hours of delay. It's the same figure the team sees in `bedrock-admin users`.

## Who can do what

| Who | Can |
| --- | --- |
| You (the bucket's account) | Everything: read, delete, change the policy, manage groups |
| A group's reader (group admin) | Read and list the group's members' reports and usage, and the group's file, through its access point. Not write, not other setups |
| A setup's admin or Lambda | Write `<their account>/*` only. Not read the bucket: they use `bedrock-admin usage`, or a group you make of their account |
| Anyone else | Nothing |

A report never holds credentials, prompts or model output. A failed report is only a warning for
the team: it never stops their `apply`, `uninstall` or monthly Lambda.

## Add or remove accounts

With `--org-id` (or the default), new accounts of the organization can report without any change.
With `--accounts`, run `fleet init --accounts` again with the full new list; it updates the policy.

A setup that stops reporting keeps its last report in the bucket. Delete
`<account>/<id>.json` (and its versions) yourself to drop it from `fleet report`.

## Send the bucket's events to the web app

The [fleet web app](fleet-web-guide.md) pulls the bucket every 5 minutes. To have it update within
seconds of each report instead:

```bash
bedrock-fleet init --events
```

It adds, in the bucket's region:

- an SQS queue `bedrock-events-<bucket>` (SSE, 20 s long polling, tagged
  `bedrock-admin:report-events=<bucket>` so the app finds it), whose policy lets only your bucket
  in your account send to it (`aws:SourceArn`, `aws:SourceAccount`) and denies requests without TLS;
- a dead-letter queue `bedrock-events-<bucket>-dlq`, which keeps for 14 days an event the app
  failed on 5 times;
- a bucket notification `bedrock-admin-report-events` for every `.json` object created or deleted.
  Other notifications of the bucket are kept.

Later `fleet init` runs check the queue's settings, policy and tag and put back what changed.
`fleet init --events=false` removes the notification and both queues; running web apps fall back
to pulling. An event only tells the app which object changed: it re-reads that object, and still
re-reads the whole bucket every hour in case an event was lost.

S3 starts sending to a new queue only a few minutes after `fleet init --events` (about 3 to 5 in
our tests) and drops the events before that. A web app started in that window reads the
bucket when it starts and picks up the rest at its hourly re-read; restart it to have them sooner.
After `--events=false`, SQS needs 60 seconds before `--events` can make a queue of the same name
again.

## Stop collecting

Ask the teams to remove `report:` and run `apply` (it removes the daily schedule). Then empty and delete the bucket in the S3 console or with the AWS CLI;
`fleet` doesn't delete it.

## Cheat sheet

| Task | Command |
| --- | --- |
| Create the bucket | `bedrock-fleet init` (`--bucket NAME`, `--region REGION` to choose) |
| Check or fix it | `bedrock-fleet init` |
| Only some accounts may report | `bedrock-fleet init --accounts 111111111111,222222222222` |
| See what `fleet init` would change | `bedrock-fleet init --dry-run` |
| Let the web app update within seconds | `bedrock-fleet init --events` (`--events=false` removes it) |
| Read every setup's latest report | `bedrock-fleet report` |
| One setup in full | `bedrock-fleet show ACCOUNT/ID` (`--month`, `--compare`, `--json`) |
| An account's users, one per line | `bedrock-fleet report --by user --account ACCOUNT` (`--id ID`, `--product NAME`) |
| Full reports as JSON | `bedrock-fleet report --json` |
| Each team's active users and spend | `bedrock-fleet report --by product` |
| The fleet, or one team, per day | `bedrock-fleet report --by day` (`--product NAME`) |
| The fleet, or one team, per month | `bedrock-fleet report --by month` (`--months N`, `--product NAME`) |
| Spend by the region called from | `bedrock-fleet report --by region` (`--call-region REGION` in other views) |
| The models by spend, and their rank over time | `bedrock-fleet report --by model` (`--months N`) |
| Against an earlier month | `bedrock-fleet report --by product --compare YYYY-MM` (also `setup`, `day`, `region`, `model`, `group`) |
| Only some setups, in any view | `bedrock-fleet report --account ACCOUNT --id ID` (each repeatable) |
| Also removed setups from earlier months | `bedrock-fleet report --all` |
| Setups with the most users first | `bedrock-fleet report --sort onboarded` (or `set-up`, `forecast`; `spend` is the default) |
| A view to share, as CSV or Markdown | `bedrock-fleet report ... --format csv` (or `markdown`) |
| An earlier month | add `--month YYYY-MM` to `--by product` or `--by day` |
| Give a team admin their team's reports | `bedrock-fleet group add GROUP --member ACCOUNT[/ID] --reader ROLE_ARN` |
| Take a member or reader away | `bedrock-fleet group remove GROUP --member ...` (`--reader`) |
| Delete a group | `bedrock-fleet group remove GROUP` |
| See the groups | `bedrock-fleet group list`, `bedrock-fleet group show GROUP` |
| Let an account's (or one setup's) admins see it in the web app | `bedrock-fleet account set ACCOUNT[/ID] --role ROLE_ARN` |
| Stop that, or see who may | `bedrock-fleet account remove ACCOUNT[/ID]`, `bedrock-fleet account list` |
| Sign in to the web app | `bedrock-fleet web login URL` (or set `BEDROCK_FLEET_URL`) |
| Each group's setups, users and spend | `bedrock-fleet report --by group` |
| What a group sees | `bedrock-fleet report --group GROUP` (any view) |
| Group admin: save a group | `bedrock-fleet group use ACCESS_POINT_ARN` |
| Group admin: read my group, or another | `bedrock-fleet report` (`--group GROUP`) |
| Several report buckets in the account | Add `--bucket NAME` to any of these |
| Use your team setup's profile and region | Add `-f bedrock.yaml` to any of these |
