# Fleet web app guide

`bedrock-fleet-web` serves a dashboard of the fleet and the views of `bedrock-admin fleet report` on
the web, for people who shouldn't need AWS credentials to read them. Admins sign in with your identity provider (OIDC), and
each sees what the CLI would show them:

- **Global admins**, members of an IdP group you name, see the whole fleet.
- **Group admins** see the setups of the [fleet groups](central-admin-guide.md#fleet-groups) whose
  `idp_groups` list one of their IdP groups, and nothing else. Someone in several groups sees all
  of them.
- **Account admins** see the setups of one AWS account, or just one setup of it, and those
  setups' users, where the [mapping](central-admin-guide.md#account-admins)
  (`bedrock-admin fleet account set`) lists one of their IdP groups. An admin of one setup never
  sees the account's other setups. They don't see the groups page. Someone who is both a group
  admin and an account admin sees the union of both scopes.

A setup's own admin can still use `bedrock-admin usage`; for a web view of their account, or of
one setup in it (an account can host several), map their IdP group to it:

```bash
bedrock-admin fleet account set 111122223333 --idp-group platform-admins --name platform
bedrock-admin fleet account set 111122223333/dev --idp-group dev-team
```

An account mapping grants access to this web app only, not to the CLI or to S3: setup admins keep
using `bedrock-admin usage` in their account, and `bedrock-admin fleet report` stays for the
central admins and the readers of a group.

The app reads the report bucket into a database and serves pages from there, so a slow or
unreachable bucket never slows a page down. It's read-only: it never writes to the bucket, and
groups and account admins are still managed with `bedrock-admin fleet group` and `bedrock-admin
fleet account`.

## What you need

- The report bucket (`bedrock-admin fleet init`) and, for group admins, groups with `idp_groups`:

  ```bash
  bedrock-admin fleet group add team-a --member 111122223333 --idp-group fleet-team-a
  ```

- An OIDC client at your identity provider (Okta, Entra ID, Keycloak, Google Workspace, IAM
  Identity Center through an OIDC app, ...): authorization code flow, redirect URI
  `<base URL>/callback`, and the user's groups in the ID token's `groups` claim (or another claim:
  `BEDROCK_FLEET_OIDC_GROUPS_CLAIM`). The app uses PKCE, so a public client without a secret works
  too.
- A database: PostgreSQL for anything shared, or SQLite for one instance.
- AWS credentials for the app that may only read the bucket (and receive its events), short-lived
  where it runs (see [AWS credentials, wherever it runs](#aws-credentials-wherever-it-runs)). Print
  the policy:

  ```text
  $ bedrock-fleet-web policy --bucket bedrock-reports-111122223333 --region us-west-2 --account 111122223333
  ```

  It allows `s3:ListBucket` and `s3:GetObject` on the bucket, and `sqs:ReceiveMessage`,
  `sqs:DeleteMessage`, `sqs:GetQueueAttributes` and `sqs:ListQueueTags` on its event queue, plus
  `sqs:ListQueues` to find it (`--events=false` leaves SQS out). Run the app in the bucket's
  account; from another account the bucket's policy would also have to allow it.

## Fresh within seconds, or within minutes

The app picks how it keeps up with the bucket when it starts, and shows it at `/healthz`
(`ingest.mode`) and in its logs:

- **Event mode**, when the bucket sends its events to an SQS queue
  (`bedrock-admin fleet init --events`, see the
  [central admin guide](central-admin-guide.md#send-the-buckets-events-to-the-web-app)) and the
  app can read it. The app finds the queue by its name and its tag `bedrock-admin:report-events`, or you set
  `BEDROCK_FLEET_QUEUE_URL`. A new report shows within seconds. It still re-reads the whole bucket
  every hour (`BEDROCK_FLEET_RESYNC_INTERVAL`) in case an event was lost.
- **Pull mode** otherwise: it re-reads the bucket every 5 minutes (`BEDROCK_FLEET_PULL_INTERVAL`),
  fetching only the objects whose ETag changed.

If the queue stops working, the app pulls instead (`ingest.fallback: true`) and tries the queue
again with a growing delay, from 30 seconds up to 15 minutes. Nothing to do on your side.

## Run it

It's one container image, for `linux/amd64` and `linux/arm64`, that runs wherever containers run:
on AWS, on any Kubernetes, or on a Docker host. Besides AWS (only to read the bucket and its queue,
and optionally to sign in to RDS), it needs only the database and your identity provider.

### The image

Each release is published on GitHub's registry as
`ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3` (also `:v1.2` and `:latest`), and every commit
to `main` as `:main` and `:sha-<commit>`. It is public, so ECS and Kubernetes pull it without
registry credentials. The image is distroless, without a shell, and runs as uid 65532. It carries
build provenance and an SBOM.

Pin it by digest, so a moved tag never changes what runs. The digest is on the release's package
page, or:

```text
$ docker buildx imagetools inspect ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3 --format '{{.Manifest.Digest}}'
sha256:<digest>
```

Then use `ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3@sha256:<digest>`. Where the app runs
needs egress to `ghcr.io`; on AWS, see [ECS Express Mode](#on-aws-ecs-express-mode). Any registry
the platform can pull from works too, if you copy the image there. To build it yourself:
`make image` (the tag `bedrock-fleet-web`).

### On your machine, to try it

With SQLite and the local sign-in, which signs you in without an identity provider. It works only
on a loopback address:

```bash
export AWS_PROFILE=central-admin
BEDROCK_FLEET_LISTEN=127.0.0.1:8080 \
BEDROCK_FLEET_BASE_URL=http://localhost:8080 \
BEDROCK_FLEET_BUCKET=bedrock-reports-111122223333 \
BEDROCK_FLEET_REGION=us-west-2 \
BEDROCK_FLEET_DATABASE_URL=sqlite:fleet.db \
BEDROCK_FLEET_SESSION_SECRET="$(openssl rand -base64 48)" \
BEDROCK_FLEET_DEV_IDP_GROUPS=fleet-admins \
BEDROCK_FLEET_GLOBAL_IDP_GROUPS=fleet-admins \
go run ./cmd/bedrock-fleet-web
```

Open <http://localhost:8080>. With `BEDROCK_FLEET_DEV_IDP_GROUPS=fleet-team-a` instead you see what
`team-a`'s admins see.

To look around without AWS, `tests/e2e/run.sh web-preview` serves a year of sample data from a fake
bucket: a global admin on <http://127.0.0.1:8088> and a group admin on <http://localhost:8089>.

### With Docker

```bash
docker run -p 8080:8080 \
  -e BEDROCK_FLEET_BASE_URL=https://fleet.example.com \
  -e BEDROCK_FLEET_BUCKET=bedrock-reports-111122223333 -e BEDROCK_FLEET_REGION=us-west-2 \
  -e BEDROCK_FLEET_DATABASE_URL='postgres://fleet@db.example.com:5432/fleet?sslmode=require' \
  -e BEDROCK_FLEET_DATABASE_PASSWORD_FILE=/run/secrets/db-password \
  -e BEDROCK_FLEET_OIDC_ISSUER=https://login.example.com -e BEDROCK_FLEET_OIDC_CLIENT_ID=bedrock-fleet-web \
  -e BEDROCK_FLEET_OIDC_CLIENT_SECRET_FILE=/run/secrets/oidc-client-secret \
  -e BEDROCK_FLEET_SESSION_SECRET_FILE=/run/secrets/session-secret \
  -e BEDROCK_FLEET_GLOBAL_IDP_GROUPS=fleet-admins \
  -v "$PWD/secrets:/run/secrets:ro" \
  ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3@sha256:<digest>
```

With SQLite, mount a volume and use `sqlite:/data/fleet.db`; run one instance only. For the AWS
credentials, see [AWS credentials, wherever it runs](#aws-credentials-wherever-it-runs).

### On AWS: ECS Express Mode

[`deploy/aws/bedrock-fleet-web-ecs.yaml`](deploy/aws/bedrock-fleet-web-ecs.yaml) runs the app on Fargate
behind an HTTPS load balancer with ECS Express Mode, with RDS PostgreSQL in private subnets. The
database password and the session key are generated into Secrets Manager. The task role may only
read the bucket and receive its events. The tasks pull the image from `ghcr.io`, which has no VPC
endpoint: give the stack public `ServiceSubnetIds` (the tasks, and the one-off `db setup-iam` task,
then get a public IP) or private subnets with a NAT gateway. They need that egress for your
identity provider too, unless it's inside the VPC. In the bucket's account and region:

```text
$ aws cloudformation deploy --stack-name bedrock-fleet-web --template-file deploy/aws/bedrock-fleet-web-ecs.yaml \
    --capabilities CAPABILITY_IAM --parameter-overrides \
    Image=ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3@sha256:<digest> \
    Bucket=bedrock-reports-111122223333 OidcIssuer=https://login.example.com OidcClientId=bedrock-fleet-web \
    GlobalIdPGroups=fleet-admins VpcId=vpc-0abc VpcCidr=10.0.0.0/16 ServiceSubnetIds=subnet-0a,subnet-0b \
    DatabaseSubnetIds=subnet-0c,subnet-0d
$ aws cloudformation describe-stacks --stack-name bedrock-fleet-web --query 'Stacks[0].Outputs'
```

`VpcCidr` is the VPC's CIDR (`aws ec2 describe-vpcs --vpc-ids vpc-0abc --query 'Vpcs[0].CidrBlock'`):
the load balancer's addresses are in it, so the app believes the `X-Forwarded-For` it adds and the
Sign-ins page shows each client's IP. `AuditRetention` (default `365d`, `0` for forever) is how
long sign-ins are kept.

Without a domain, the service's URL is known only once it exists: deploy again with
`BaseUrl=https://<Endpoint>`, and register `<BaseUrl>/callback` with your IdP. With your own
domain, the URL is known up front: add `DomainName=fleet.example.com` and `CertificateArn=` an ACM
certificate for it in the region, and register `https://fleet.example.com/callback`. The stack adds
the certificate to the Express Mode listener and the name to the service's listener rule, and, with
`HostedZoneId`, an alias record in that Route 53 zone; otherwise point the name at the `DnsTarget`
output. Express Mode owns that rule; the stack adds the name again on each deploy, but an Express
Mode change made outside the stack can drop it.

For a confidential client, put its secret in Secrets Manager and pass `OidcClientSecretArn`.
`AccountNames` sets the account names. `DatabaseAuth=iam` signs the app in to the database with
IAM tokens instead of a password: the stack turns on IAM authentication, runs `bedrock-fleet-web db
setup-iam` once in a task (its log group is in the stack), and gives the task role
`rds-db:connect` on the `fleet_app` user only. The database has deletion protection and is
snapshotted when the stack deletes it.

### On Kubernetes: Helm

Create a Secret with `database-url`, `session-secret` and, for a confidential client,
`oidc-client-secret`, then:

```text
$ helm install fleet deploy/helm/bedrock-fleet-web \
    --set image.tag=v1.2.3,image.digest=sha256:<digest> \
    --set existingSecret=bedrock-fleet-web \
    --set config.baseURL=https://fleet.example.com,config.bucket=bedrock-reports-111122223333,config.region=us-west-2 \
    --set config.oidc.issuer=https://login.example.com,config.oidc.clientID=bedrock-fleet-web \
    --set 'config.globalIdPGroups={fleet-admins}' \
    --set ingress.enabled=true,ingress.host=fleet.example.com
```

The chart uses the [published image](#the-image). For the AWS credentials on EKS and on other clusters, see
[AWS credentials, wherever it runs](#aws-credentials-wherever-it-runs). Account names go in `config.accountNames` (quote the IDs in a values file). For
[IAM database authentication](#iam-database-authentication), set `config.databaseIAMAuth=true` and
a `database-url` without a password.
`devPostgres.enabled=true` adds a throwaway PostgreSQL, for trying the chart only. See
[`values.yaml`](deploy/helm/bedrock-fleet-web/values.yaml) for the rest.

### AWS credentials, wherever it runs

The app reads AWS credentials the standard SDK way, so give it a role with the policy from
`bedrock-fleet-web policy`, through the first of these that fits. All but the last are short-lived and
renewed by themselves; the app holds no AWS secret.

| Where | How | Set up |
| --- | --- | --- |
| ECS, Fargate | The task role | The [ECS stack](#on-aws-ecs-express-mode) makes it |
| EKS | EKS Pod Identity, or IRSA | A pod identity association for the service account, or the annotation `eks.amazonaws.com/role-arn` in `serviceAccount.annotations` |
| EC2 | The instance profile | IMDSv2, with a hop limit of 2 for a container |
| Another Kubernetes cluster | A web identity: the pod's service account token | Register the cluster's service account issuer as an IAM OIDC identity provider, trust it in the role for `system:serviceaccount:<namespace>:<service account>`, and set `aws.webIdentity.roleArn` |
| Any host with a certificate | [IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html) | The signing helper in `serve` mode next to the app (below) |
| Any host with an OIDC token | A web identity | `AWS_ROLE_ARN`, and `AWS_WEB_IDENTITY_TOKEN_FILE` pointing to a token file that something else keeps fresh |
| Anywhere, last resort | A static access key of an IAM user with only that policy | A credentials file from a secret, with `AWS_SHARED_CREDENTIALS_FILE`, rather than `AWS_*` variables; rotate it |

The image has no shell, so `credential_process` can't run in it. For IAM Roles Anywhere, run the
[signing helper](https://github.com/aws/rolesanywhere-credential-helper) as a sidecar that serves
credentials on loopback like the instance metadata service, and point the app at it. AWS doesn't
publish an image of the helper: build one. In the chart:

```yaml
extraContainers:
  - name: aws-credentials
    image: registry.example.com/aws-signing-helper:1.7.0
    args: [serve, --port, "9911", --certificate, /iamra/tls.crt, --private-key, /iamra/tls.key,
           --trust-anchor-arn, "arn:aws:rolesanywhere:us-west-2:111122223333:trust-anchor/EXAMPLE",
           --profile-arn, "arn:aws:rolesanywhere:us-west-2:111122223333:profile/EXAMPLE",
           --role-arn, "arn:aws:iam::111122223333:role/bedrock-fleet-web"]
    volumeMounts: [{name: iamra, mountPath: /iamra, readOnly: true}]
extraVolumes:
  - {name: iamra, secret: {secretName: bedrock-fleet-web-iamra}}   # tls.crt and tls.key, for example from cert-manager
extraEnv:
  - {name: AWS_EC2_METADATA_SERVICE_ENDPOINT, value: "http://127.0.0.1:9911/"}
```

On a Docker host, run the helper in its own container and the app with `--network container:<the
helper>` and the same `AWS_EC2_METADATA_SERVICE_ENDPOINT`.

The role lives in the bucket's account.

### IAM database authentication

On RDS or Aurora PostgreSQL, the app can sign in with 15-minute tokens made from its AWS identity,
so no database password is stored anywhere it runs. Turn on IAM authentication on the database,
then, once, as the database's admin user:

```text
$ BEDROCK_FLEET_DATABASE_URL='postgres://postgres@fleet.abc123.us-west-2.rds.amazonaws.com:5432/fleet?sslmode=require' \
  BEDROCK_FLEET_DATABASE_PASSWORD_FILE=admin-password bedrock-fleet-web db setup-iam
```

This creates the tables and the `fleet_app` user (`--user` to change it), grants it `rds_iam`, and
gives it the tables. Add `rds-db:connect` on that user to the app's identity
(`bedrock-fleet-web policy … --db-resource-id db-ABCDEFGHIJKL`, the database's resource ID), then run the
app with `BEDROCK_FLEET_DATABASE_IAM_AUTH=true`, the user in the URL, no password, and TLS:
`postgres://fleet_app@fleet.abc123.us-west-2.rds.amazonaws.com:5432/fleet?sslmode=require`. A token
is made for each new connection. Password URLs keep working everywhere else.

## Settings

Environment variables, or a YAML file named by `BEDROCK_FLEET_CONFIG` (the keys in brackets);
variables win. Secrets come only from variables, or from a file with `_FILE`.

| Variable | Default | |
| --- | --- | --- |
| `BEDROCK_FLEET_BASE_URL` (`base_url`) | required | The app's external URL; https outside a loopback address |
| `BEDROCK_FLEET_BUCKET` (`bucket`) | required | The report bucket |
| `BEDROCK_FLEET_REGION` (`region`) | required | The bucket's region |
| `BEDROCK_FLEET_DATABASE_URL` (`database_url`) | required | `postgres://USER@HOST:5432/DB?sslmode=require` or `sqlite:PATH` |
| `BEDROCK_FLEET_DATABASE_PASSWORD`, `_FILE` | | Added to a postgres URL without one |
| `BEDROCK_FLEET_DATABASE_IAM_AUTH` (`database_iam_auth`) | `false` | Sign in to RDS or Aurora PostgreSQL with IAM tokens, no password (see [IAM database authentication](#iam-database-authentication)) |
| `BEDROCK_FLEET_OIDC_ISSUER` (`oidc.issuer`) | required | The IdP's issuer URL |
| `BEDROCK_FLEET_OIDC_CLIENT_ID` (`oidc.client_id`) | required | |
| `BEDROCK_FLEET_OIDC_CLIENT_SECRET`, `_FILE` | | Empty for a public client |
| `BEDROCK_FLEET_OIDC_SCOPES` (`oidc.scopes`) | `openid email profile` | Comma-separated; add the scope your IdP needs for the groups claim, if any |
| `BEDROCK_FLEET_OIDC_GROUPS_CLAIM` (`oidc.groups_claim`) | `groups` | The claim with the IdP groups |
| `BEDROCK_FLEET_OIDC_IDP_LOGOUT` (`oidc.idp_logout`) | `false` | Sign out at the IdP too (see [Signing out of the IdP too](#signing-out-of-the-idp-too)) |
| `BEDROCK_FLEET_GLOBAL_IDP_GROUPS` (`global_idp_groups`) | required | IdP groups of the global admins, comma-separated |
| `BEDROCK_FLEET_SESSION_SECRET`, `_FILE` | required | At least 32 bytes; seals the session cookies |
| `BEDROCK_FLEET_SESSION_TTL` (`session_ttl`) | `8h` | How long a sign-in lasts |
| `BEDROCK_FLEET_GROUP_REFRESH` (`group_refresh`) | `15m` | How often a signed-in admin's IdP groups are checked again; at least `1m` |
| `BEDROCK_FLEET_AUDIT_RETENTION` (`audit_retention`) | `365d` | How long sign-ins are kept: days (`90d`) or a duration, at least `1d`; `0` keeps them forever. Older ones are deleted every hour, in batches |
| `BEDROCK_FLEET_TRUSTED_PROXIES` (`trusted_proxies`) | | Your load balancer's or ingress controller's addresses (CIDRs or IPs, comma-separated). Only from these is `X-Forwarded-For` believed; empty never believes it |
| `BEDROCK_FLEET_QUEUE_URL` (`queue_url`) | | The event queue; else found by tag |
| `BEDROCK_FLEET_DISCOVER_QUEUE` (`discover_queue`) | `true` | Look for the tagged queue |
| `BEDROCK_FLEET_PULL_INTERVAL` (`pull_interval`) | `5m` | Pull mode's re-read; at least `30s` |
| `BEDROCK_FLEET_RESYNC_INTERVAL` (`resync_interval`) | `1h` | Event mode's safety re-read; at least `5m` |
| `BEDROCK_FLEET_LISTEN` (`listen`) | `:8080` | |
| `BEDROCK_FLEET_DEV_IDP_GROUPS` (`dev_idp_groups`) | | Local sign-in with these IdP groups, instead of OIDC; loopback only |
| `BEDROCK_FLEET_ACCOUNT_NAMES`, `_FILE` (`account_names`) | | Names shown next to account IDs, as `111122223333=Production,444455556666=Dev` (a file may put one per line, with `#` comments) |

Changing a group's `idp_groups` takes effect within seconds in event mode (minutes in pull mode).
Someone removed from a group loses it at once; someone added gets it at their next sign-in.
Changes in the IdP (someone added to or removed from an IdP group) take effect within
`BEDROCK_FLEET_GROUP_REFRESH`, without signing out. The app checks the groups with the IdP's
refresh token when the IdP gives one: most need the `offline_access` scope for that (add it to
`BEDROCK_FLEET_OIDC_SCOPES` and allow the refresh token grant for the client). Without a refresh
token the app sends the browser back through the IdP, which is usually silent. If a refresh
brings back no groups claim (some IdPs leave out an empty one), the app also sends the browser
back through the IdP, and a sign-in without the claim is refused.

### Signing out of the IdP too

By default Sign out ends the app's session only. While the IdP's own session lasts, signing in
again needs no password. On shared computers, or wherever the next person at the keyboard
shouldn't get in without a password, set `BEDROCK_FLEET_OIDC_IDP_LOGOUT=true` (Helm
`config.oidc.idpLogout`, ECS stack `OidcIdPLogout`). Sign out then ends the app's session and
sends the browser to the IdP's `end_session_endpoint` (OpenID RP-initiated logout) with
`id_token_hint`, `client_id` and `post_logout_redirect_uri=<base URL>/signed-out`.

- It ends the whole IdP session, so it also signs the user out of every other app that uses
  the same IdP session. That's why it's off by default. As a complement, or instead, keep the
  IdP's session short (for example 8 to 12 hours, or idle timeouts of an hour or less) so a
  forgotten browser doesn't stay signed in.
- Register `<base URL>/signed-out` as a post-logout redirect URI on the client:
  - **Okta**: *Sign-out redirect URIs* on the app integration. Okta needs `id_token_hint`.
  - **Microsoft Entra ID**: add it as a redirect URI and set the *Front-channel logout URL* if you
    want it. Entra signs the user out of all Microsoft apps in that browser session.
  - **Keycloak**: *Valid post logout redirect URIs* on the client (`+` reuses the redirect URIs).
- The ID token, needed as the hint, never goes in the cookie: the app keeps it in its database,
  sealed with the session secret, under a key derived from the session, renews it at each group
  check and deletes it at sign-out. Expired ones are deleted every hour, by every replica.
- If the hint is gone (for example after a database reset), the app still sends the user to the
  IdP with `client_id` only; Keycloak then asks to confirm, and some IdPs refuse. If the IdP
  advertises no `end_session_endpoint` or can't be reached, the app logs an error and signs out of
  the app only; the signed-out page says so.
- It can't be used with the local dev sign-in.

## Pages

The dashboard (`/`) answers how much the fleet spends, where it's heading and what with:

- Cards: spend so far against the same day of the compare month, the end-of-month forecast against
  the compare month's total, active users, setups reporting (and stale ones), and users near their
  limit or paused. "Near" is at least 80% of each user's own limit, so the threshold differs per
  user; the card splits the count by group (the first three, then "+N more"), or by setup when no
  setup is in a group.

  Each card opens the page behind its number, keeping the group and product filters: spend and
  forecast open `/setups` sorted by them, active users `/users?status=active`, setups reporting
  `/setups` oldest report first (its "N stale" line `/setups?reporting=stale`), and users near
  their limit `/users?status=paused,near` by share of the limit used, highest first. Those pages
  show the setups now, so for an earlier month only the spend card links, to that month's days.
- **Spend, month over month**: the month's spend by day of month, cumulative or daily, with the
  forecast dashed to the month's end and a line for each compare month (up to 12; the first is the
  one the cards and breakdowns compare with, the previous month by default, `compare=none` for
  none).
- **Monthly trend**: the last 12 months, the current one with its forecast remainder outlined.
- **Model ranking over time**: each model's rank by spend per month or per day, as a bump chart, or
  its share or spend; hover for its spend, share and users. The charts run oldest to newest; their
  **Table** view lists the newest first: the days and months top down (with the forecast in its
  own column), and in the ranking the periods left to right, rows by the newest period's rank,
  the model column fixed while the table scrolls sideways. **Top models** lists the month's
  first five, their spend and users and their move since the month before; in a narrow window
  it drops the users column rather than cut the model names.
- Spend by the region users call from (as billed), by product and by group (for global and group
  admins), with the change.
- The setups, with their groups (for global and group admins), status, users, spend, change,
  forecast and last report; search, sort,
  CSV, and a link to each setup's page. Setups uninstalled or moved before this month are left
  out of the table, as in `fleet report`, but still count in the sums.

Filters: month, compare months, group, product and the region called from. Every chart has a
**Table** view with the same numbers, which is also what you see without JavaScript.

A setup's page (`/setups/<account>/<id>`) has its cards, its spend by day against the compare
month with the forecast days outlined, where its users call from, its models, its configuration
from the last report (version, region, models, limits, alerts, web search, e-mails) and its users,
with their regions, status, spend, share of their limit and forecast. A setup outside your groups
is a 404, the same as one that doesn't exist.

| Page | Shows | Like |
| --- | --- | --- |
| `/` | The dashboard | `fleet report` (the summary) |
| `/setups` | Each setup's latest report, with forecast and change; Reporting picks the stale ones (no report for 24 hours) | `fleet report --compare` |
| `/setups/<account>/<id>` | One setup | `fleet show <account>/<id>` |
| `/users` | An account's users (pick the account), or, with a status (active this month, paused, near limit, not set up), those users of every account you see, with their spend, limit and share used | `fleet report --by user --account ...` |
| `/regions` | Spend by the region users call from | `fleet report --by region` |
| `/models` | Spend per model | `fleet report --by model` |
| `/products` | Each product's active users and spend in a month | `fleet report --by product` |
| `/spend` | Spend over time (**Spend** in the sidebar): a chart over a table, per day of a month (`by=day`, the default, with a daily or cumulative chart) or per month over the last months (`by=month`, with the current month's forecast remainder); `/days` and `/months` redirect here with their query | `fleet report --by day`, `--by month` |
| `/groups` | Each group's setups, users and spend (global and group admins) | `fleet report --by group` |
| `/access` | Who may see what: the global IdP groups, each group's IdP groups and setups, the account admins' accounts with the IdP groups of the whole account and of single setups, and each person's last sign-in (time and result) with a link to their sign-ins (global admins) | `fleet group list`, `fleet account list` |
| `/audit` | Sign-ins, sign-outs and denials, newest first, 100 a page (`page=`), filtered by event, role (global, group, account, none), person (`person=`, an email) and dates (`from=`, `to=`, both included) (global admins) | |

The foot of the sidebar shows **Updated** and the time the app last loaded the reports (with the
date when it isn't today; hover it for the latest report's time). It turns amber and reads **Not
updating** when the app can't read its database or the last bucket sync failed. Below it is your
account: who you are and your role (**Global admin**, **Group admin:** and your groups, or
**Account admin:** and your accounts, as "name (ID)" when they have a name, or `ID/setup` for one
setup). Click
it, or press Enter on it, for the account menu: the theme (**Light**, **Dark**, or **System** to
follow the browser), **Docs** (this guide), the version, and **Sign out**. Esc or a click outside
closes the menu. The button next to the logo collapses the sidebar to icons; the app remembers it
in this browser. The rail keeps the freshness icon (amber when stale) and your initials, which
open the same menu.

The top bar shows where you are on the left and three things on the right:

- **Search** (or ⌘K on a Mac, Ctrl+K elsewhere) finds setups (by ID), accounts (by name or ID),
  users (by email) and models in your scope. Arrow keys move through the results, Enter opens one
  and Esc closes the search. A setup opens its page; an account its setups; a user the users of
  their setup with their row marked; a model the models page with its row marked. A group admin
  finds only their groups' setups, accounts and users; an account admin only their accounts' or
  setups'.
- **Needs attention**, a bell with a count, shown only when something needs it: setups with no
  report for over 24 hours, paused users and users near their limit, in your scope. Each line
  opens the page that lists them, as the dashboard's cards do.
- Your **scope**: **Global**, **Group:** and your group, or **Account admin:** and your account or
  setup, such as `Account admin: platform (111122223333)` or `Account admin: 111122223333/dev`
  (with **+N** for more; hover it for the full list).

Below 960 px wide, the search shrinks to an icon.

Every page shows its notices the same way: in boxes right under the title and filters, above the
tables, marked **info** (for example how many removed setups are hidden), **warning** (missing
daily usage, users a report doesn't list, objects the app can't read) or **error** (a bad filter).
Columns that need explaining have an **ⓘ** button in their header: hover or focus it (Tab) for the
column's meaning. A table's one-line total sits under its title, and an empty table says why.

Each report page takes the same filters as the CLI (account, id, group, product, call region, month,
months, sort). You pick filters from lists rather than type
them: accounts (as `Name (ID)` when named), setups, products and groups come from the setups
you may see, so a group admin is offered only their groups' accounts and setups (and an account
admin only their own setups); an admin who may see only one account has no Account list (an
`account=` link still works); months are the
ones with data, newest first. The **Setup** list (the `id` parameter) follows the chosen account,
and every list's empty choice is **All**. A list longer than 50 is a
text box that suggests the values as you type. A filter applies as soon as it changes (a text box
when you leave it or press Enter); without JavaScript, a **Show** button applies them. The URL
parameters are unchanged, so links and bookmarks with several accounts (`account=a,b`) still work.
Filters left at **All** stay out of the URL (`/audit?event=denied`, not `?event=denied&role=`).
The pages have no download button; `fleet report --format csv` is the main export. For scripts,
adding `format=csv` to a report page's URL (all but `/users`) returns its table as CSV with the
same filters and order, for the signed-in user.
Only the tables' search boxes take free text. Like `fleet report`, `/setups` hides setups
uninstalled or moved before this month (a notice says how many); tick **Show removed setups** (`all=1`, like
`--all`) to show them, with a `moved to <account>/<id>` status for moved ones. Spend is the setup's
tracked spend from its daily usage when that is fresh, else its budgets' spend, as in the CLI. A group admin's `group` filter offers only
their own groups, and doesn't show for an admin of one group (a `group=` link still works).
Amounts show as dollars (`$1,234.56`); setup IDs, accounts, emails, regions and models stay on one
line, cut with an ellipsis when long (hover for the full text). `/api/dashboard` and `/api/setups/<account>/<id>` return the pages' data as JSON
for the signed-in user, with the same filters, and `/api/search` the search's index of their scope; signed out, they answer 401 rather than redirect.

Click a column header to sort a report page's table by it; click it again to flip the order. The
order is in the URL (`sort=<column>&dir=asc|desc`), so the filters, `format=csv` and bookmarks keep
it, and it works without JavaScript. `sort` is the column's header in lower case with spaces as
dashes and units left out (`spend`, `set-up`, `region`, `vs` for the change column); an unknown
column is a 400 that lists the page's columns. Numbers sort largest first and text A to Z unless
`dir` says otherwise; cells with no value (`-`) go last either way, and ties keep the page's
order. **Active** (`3/9`) sorts by the active users, not the share. The day and month tables
(`/spend?by=day`, `/spend?by=month`) list the newest first by default, and so does their CSV; `sort=date&dir=asc`
or `sort=month&dir=asc` gives the oldest first. `/setups` sorts by spend by
default; the CLI's `fleet report --sort` keys (`spend`, `forecast`, `set-up`, `onboarded`) work
the same here, and the other columns are web-only. The dashboard's setups, a setup's users, and
the access and audit tables sort in the page instead.

Charts and the access and audit pages are web-only, and changes (groups, setups) stay in the CLI.

Health, for load balancers and monitoring, without signing in:

- `/readyz`: 200 once the app has data to serve, else 503.
- `/healthz`: always 200 while the process runs, with `status` `ok` or `degraded` (the database or
  the last sync failed), the ingest mode and the time of the last sync. It holds no account IDs,
  queue URLs or error text; those are in the logs.

## Security

- Sign-in: OIDC authorization code with PKCE, state and nonce; the ID token is checked against the
  issuer's keys. The session is an encrypted, `HttpOnly`, `SameSite=Lax` cookie (`__Host-`,
  `Secure` over https) holding only the subject, email, the IdP groups that matter to the app and,
  if the IdP gave one, the refresh token. The groups are checked with the IdP again every
  `BEDROCK_FLEET_GROUP_REFRESH`; losing them all ends the session.
- Every page and CSV is filtered on the server by the caller's groups, checked again on each
  request against the current groups.
- Sign-out needs a CSRF token; there's nothing else to change. By default it ends the app's
  session only, not the IdP's: while the IdP's session lasts, signing in again needs no password.
  `BEDROCK_FLEET_OIDC_IDP_LOGOUT` signs out of the IdP too (see
  [Signing out of the IdP too](#signing-out-of-the-idp-too)); its `form-action` then also allows
  the IdP's origin, for the redirect after Sign out.
- The client authenticates to the token endpoint with `client_secret_basic`, or
  `client_secret_post` when the IdP's discovery lists only that, and sends each code or refresh
  token once: it doesn't retry the other way, which some IdPs treat as a replayed code.
- Pages send a strict Content-Security-Policy (`script-src 'self'`, `style-src 'self'`, no inline
  script or style, no other origin), `X-Frame-Options: DENY` and HSTS over https. The charts use
  [Apache ECharts](https://echarts.apache.org/) 5.5.1 (Apache-2.0), built into the binary and
  served by the app: no CDN, nothing loaded from elsewhere. The logo and favicon are the SUSE
  chameleon, embedded too: the dark-background variant is the chameleon of
  `https://www.suse.com/siteassets/layout/suse-white-logo-green.svg` and the light-background one
  `https://static.scc.suse.com/assets/landing/chameleon-….svg`, both unchanged. SUSE and the
  chameleon are trademarks of SUSE LLC, used under the [SUSE brand guidelines](https://brand.suse.com/suse-logo);
  if you rebrand the app, replace `internal/fleetweb/web/static/suse-chameleon-*.svg`. Static files are served with a content
  hash, so browsers cache them until the next release. CSV cells that start like a formula (`=`, `+`, `-`, `@`) get a leading `'`.
- Sign-ins, sign-outs, denials and group changes found by the group check (`access-changed`) go to the audit log (`/audit`) with the subject, email, roles and the client's IP,
  and the raw addresses (the peer and any `X-Forwarded-For`) in the IP's tooltip. `X-Forwarded-For`
  is believed only when the peer is in `BEDROCK_FLEET_TRUSTED_PROXIES`, and then the app takes the
  rightmost address that isn't a trusted proxy: a client can prepend addresses but not replace the
  one your proxy added. Set it to your load balancer's addresses (the ECS template sets the VPC's
  CIDR); left empty, the IP is the peer's, which behind a proxy is the proxy's. Sign-ins are kept for
  `BEDROCK_FLEET_AUDIT_RETENTION` (a year by default).

## Troubleshooting

| Symptom | Cause |
| --- | --- |
| "You have no access" after sign-in | None of your IdP groups is in `BEDROCK_FLEET_GLOBAL_IDP_GROUPS` or a group's `idp_groups`, or the IdP doesn't send the groups claim (check the scopes and the claim name) |
| `/healthz` says `pull` with `fallback: true` | The queue is configured or tagged but the app can't read it: check the task role's SQS rights |
| `/healthz` says `degraded` | The database or the bucket can't be read; the app serves the last data it has. See the logs |
| Sign-in fails with a redirect URI error | Register exactly `<BEDROCK_FLEET_BASE_URL>/callback` with the IdP |
