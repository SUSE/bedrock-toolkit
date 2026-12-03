# Fleet web app guide

`bedrock-fleet-web` serves a dashboard of the fleet and the views of `bedrock-fleet report` on
the web. People sign in with the AWS identity they already have (an IAM Identity Center
permission set, a role or an IAM user): `bedrock-fleet web login <url>` for admins, `bedrock web
login <url>` for Bedrock users. Each sees what the CLI would show them:

- **Global admins**, whose IAM role matches `BEDROCK_FLEET_GLOBAL_ROLES`, see the whole fleet.
- **Group admins** are the IAM readers of a [fleet group](central-admin-guide.md#fleet-groups)
  (`bedrock-fleet group add --reader`), and see its setups and nothing else. Someone who reads
  several groups sees all of them.
- **Account admins** see the setups of one AWS account, or just one setup of it, and those
  setups' users, where the [mapping](central-admin-guide.md#account-admins)
  (`bedrock-fleet account set --role`) lists their role. An admin of one setup never sees the
  account's other setups. They don't see the groups page. Someone who is both a group admin and
  an account admin sees the union of both scopes.
- **Bedrock users**, signed in with their personal `bedrock-user-<id>-<name>` role (what
  `bedrock setup` gave them), see [My usage](#my-usage): their own spend, limit, forecast, status
  and models, and nobody else's.

Anyone else gets a "No access" page that shows the role they signed in as and how to get access.
Everyone signed in, with or without access, can open [Your profile](#your-profile) to see why.
Access is worked out again on every request from the current settings and mappings, so a change
applies without signing in again.

A setup's own admin can still use `bedrock-admin usage`; for a web view of their account, or of
one setup in it (an account can host several), map their role to it:

```bash
bedrock-fleet account set 111122223333 --role 'arn:aws:iam::111122223333:role/AWSReservedSSO_AdministratorAccess_*' --name platform
bedrock-fleet account set 111122223333/dev --role arn:aws:iam::111122223333:role/dev-team
```

An account mapping grants access to this web app only, not to the CLI or to S3: setup admins keep
using `bedrock-admin usage` in their account, and `bedrock-fleet report` stays for the
central admins and the readers of a group.

The app reads the report bucket into a database and serves pages from there, so a slow or
unreachable bucket never slows a page down. It's read-only: it never writes to the bucket, and
groups and account admins are still managed with `bedrock-fleet group` and `bedrock-fleet account`.

## What you need

- The report bucket (`bedrock-fleet init`) and, for group admins, groups with readers:

  ```bash
  bedrock-fleet group add team-a --member 111122223333 --reader arn:aws:iam::444455556666:role/team-a-lead
  ```

- The IAM roles of your global admins, such as an Identity Center permission set's role
  (`arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*`; the `*` matches the suffix
  Identity Center adds).
- A URL for the app, over https, that people can reach. Sign-in requests are signed for exactly
  this URL (`BEDROCK_FLEET_BASE_URL`).
- Outbound https from the app to AWS STS (`sts.amazonaws.com` and `sts.<region>.amazonaws.com`),
  to check sign-ins. The app's own identity needs no STS rights for that.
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
  (`bedrock-fleet init --events`, see the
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
on AWS, on any Kubernetes, or on a Docker host. Besides AWS (to read the bucket and its queue, to
check sign-ins with STS, and optionally to sign in to RDS), it needs only the database.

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
needs egress to `ghcr.io`; on AWS, see [ECS with fixed IPs](#on-aws-ecs-with-fixed-ips). Any registry
the platform can pull from works too, if you copy the image there. To build it yourself:
`make image` (the tag `bedrock-fleet-web`).

### On your machine, to try it

With SQLite and the local sign-in, which signs everyone in as one role without AWS sign-in. It
works only on a loopback address:

```bash
export AWS_PROFILE=central-admin
BEDROCK_FLEET_LISTEN=127.0.0.1:8080 \
BEDROCK_FLEET_BASE_URL=http://localhost:8080 \
BEDROCK_FLEET_BUCKET=bedrock-reports-111122223333 \
BEDROCK_FLEET_REGION=us-west-2 \
BEDROCK_FLEET_DATABASE_URL=sqlite:fleet.db \
BEDROCK_FLEET_SESSION_SECRET="$(openssl rand -base64 48)" \
BEDROCK_FLEET_GLOBAL_ROLES='arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*' \
BEDROCK_FLEET_DEV_ROLE=arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_0a1b2c \
go run ./cmd/bedrock-fleet-web
```

Open <http://localhost:8080>. With `BEDROCK_FLEET_DEV_ROLE` set to one of `team-a`'s readers instead
you see what `team-a`'s admins see, and with a `bedrock-user-<id>-<name>` role, a user's My usage.

### On your machine, against a real bucket

To check the app against a real fleet without deploying it, sign in to the central account and run:

```bash
make web-local PROFILE=central-admin
```

It builds the binaries and serves <http://localhost:8080> in pull mode, read-only: it lists and
reads the report bucket (`bedrock-reports-<account>`, or `BUCKET=`) and never writes to it. The
copy lives in SQLite under `~/.cache/bedrock-fleet-web/`, and the role you're signed in as is the
global admin (`GLOBAL_ROLES=` to change it). Sign in with real AWS sign-in:

```bash
bedrock-fleet web login http://localhost:8080 --profile central-admin
```

`PORT=` picks another port. `NOW=2026-12-01T09:00:00Z` sets the app's clock, to see a date such as
the first of a month; see [`BEDROCK_FLEET_NOW`](#settings).

To look around without AWS, `tests/e2e/run.sh web-preview` serves a year of sample data from a fake
bucket: a global admin on <http://127.0.0.1:8088> and a group admin on <http://localhost:8089>.

### With Docker

```bash
docker run -p 8080:8080 \
  -e BEDROCK_FLEET_BASE_URL=https://fleet.example.com \
  -e BEDROCK_FLEET_BUCKET=bedrock-reports-111122223333 -e BEDROCK_FLEET_REGION=us-west-2 \
  -e BEDROCK_FLEET_DATABASE_URL='postgres://fleet@db.example.com:5432/fleet?sslmode=require' \
  -e BEDROCK_FLEET_DATABASE_PASSWORD_FILE=/run/secrets/db-password \
  -e BEDROCK_FLEET_SESSION_SECRET_FILE=/run/secrets/session-secret \
  -e BEDROCK_FLEET_GLOBAL_ROLES='arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*' \
  -v "$PWD/secrets:/run/secrets:ro" \
  ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3@sha256:<digest>
```

With SQLite, mount a volume and use `sqlite:/data/fleet.db`; run one instance only. For the AWS
credentials, see [AWS credentials, wherever it runs](#aws-credentials-wherever-it-runs).

### On AWS: ECS with fixed IPs

[`deploy/aws/bedrock-fleet-web-ecs.yaml`](deploy/aws/bedrock-fleet-web-ecs.yaml) runs the app on Fargate
behind a network load balancer with a fixed public IP (an Elastic IP), with RDS PostgreSQL in
private subnets. The load balancer terminates TLS with your ACM certificate. The
database password and the session key are generated into Secrets Manager. The task role may only
read the bucket and receive its events. The tasks run in the public subnets with a public IP, to
pull the image from `ghcr.io` and reach S3 and STS without a NAT gateway; only the load balancer may
connect to them. Add `StsVpcEndpoint=true` for an STS interface endpoint in the VPC (this region's
STS). In the bucket's account and region:

```text
$ aws cloudformation deploy --stack-name bedrock-fleet-web --template-file deploy/aws/bedrock-fleet-web-ecs.yaml \
    --capabilities CAPABILITY_IAM CAPABILITY_AUTO_EXPAND --parameter-overrides \
    Image=ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3@sha256:<digest> \
    Bucket=bedrock-reports-111122223333 \
    'GlobalRoles=arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*' \
    DomainName=fleet.example.com CertificateArn=arn:aws:acm:us-east-1:111122223333:certificate/<id> \
    VpcId=vpc-0abc PublicSubnetIds=subnet-0a,subnet-0b DatabaseSubnetIds=subnet-0c,subnet-0d
$ aws cloudformation describe-stacks --stack-name bedrock-fleet-web --query 'Stacks[0].Outputs'
```

The template uses the `AWS::LanguageExtensions` transform for its deletion policies, so every
create and update needs `CAPABILITY_AUTO_EXPAND`; without it CloudFormation refuses the change.

| Parameter | Default | |
| --- | --- | --- |
| `DomainName`, `CertificateArn` | | The app's name and an ACM certificate for it in this region. The URL becomes `https://<DomainName>` |
| `HostedZoneId` | | A Route 53 zone of `DomainName`: the stack adds an alias record. Without it, ask for A records (below) |
| `BaseUrl` | `https://<DomainName>` | Only to override the URL, for example for a test through a local forward |
| `PublicSubnetIds` | | Public subnets in different zones. The load balancer's IP is in the first one |
| `SecondIp` | `false` | `true` adds the second subnet's zone with a second IP, so a zone failure doesn't take the app down. Turning it on or off keeps the first IP |
| `IpAllocationId`, `SecondIpAllocationId` | | Existing Elastic IPs to use instead of new ones, for example ones IT already allow-listed |
| `AllowedCidr` | `0.0.0.0/0` | Who may connect, for example your VPN's range |
| `TaskCount` | `1` | Tasks to run. Deploys start the new task before stopping the old one, so one task has no downtime on deploys |
| `AuditRetention` | `365d` | How long sign-ins are kept; `0` keeps them forever |
| `RetainOnDelete` | `true` | `true`: the database has deletion protection and is snapshotted when the stack deletes or replaces it, and the Elastic IPs and the app's log group are kept. `false`: deleting the stack deletes them all, for environments you tear down and set up again |
| `DatabaseSnapshot` | | Create the database from this RDS snapshot, for example the final one a deleted stack left. Keep the same value on every update: changing or clearing it replaces the database |

With `RetainOnDelete=true`, the Elastic IPs are kept when the stack is updated or deleted, so an
allow-list or DNS record that uses them stays right; release one with `aws ec2 release-address`
once it's no longer needed. Before handing an Elastic IP to DNS, pin its allocation ID (`eipalloc-...`,
from `aws ec2 describe-addresses --public-ips <ip>`) in `IP_ALLOCATION_ID` (and `SECOND_IP_ALLOCATION_ID`
with `SecondIp=true`) in your `ENV_FILE`: upgrades on an existing stack keep the stack's own `Ip`
resource safely, and any future teardown + reinstall reattaches the exact same IP. After `SecondIp=true`,
the second IP serves within a few minutes; wait for it before turning it off again, or the update fails
and rolls back.

The load balancer keeps each client's IP (client IP preservation), so the Sign-ins page shows it
without trusting any `X-Forwarded-For`. A deploy takes about two minutes (rolling, with a circuit
breaker that rolls back a task that never becomes ready).

#### What to ask IT

1. A certificate, which you request in the stack's account and region:

   ```text
   $ aws acm request-certificate --domain-name fleet.example.com --validation-method DNS
   $ aws acm describe-certificate --certificate-arn <arn> \
       --query 'Certificate.DomainValidationOptions[0].ResourceRecord'
   ```

   Then ask: "Please add the CNAME record `<Name>` with the value `<Value>` to the `example.com`
   zone to validate an AWS certificate for `fleet.example.com`, and **keep it in DNS** so ACM can
   renew the certificate automatically." Once ACM says `ISSUED`, set `DOMAIN_NAME` and
   `CERTIFICATE_ARN` (and clear `BASE_URL`) and run `env-upgrade`.
2. After the deploy (and after pinning `IP_ALLOCATION_ID` in your `ENV_FILE`): "Please add an A
   record `fleet.example.com` pointing to `<PublicIps>` (one record per IP). These IPs are fixed."
   Without your own domain, `LoadBalancerDnsName` resolves to the same IPs, but a certificate can't
   be issued for it.

Before DNS and the certificate exist, test with `CertificateArn` empty (plain TCP on port 80),
`AllowedCidr=<your IP>/32` and `BaseUrl=http://localhost:18080`. Forward that port to the IP, for
example `socat TCP-LISTEN:18080,fork,reuseaddr TCP:<PublicIps>:80`, and run
`bedrock-fleet web login http://localhost:18080`: sign-in over http is allowed on localhost only.

#### Cost

About 55 USD a month in us-east-1 with one IP and one task, before data transfer:

| Item | USD/month |
| --- | --- |
| Network load balancer (plus a few cents of NLCU for this traffic) | 16.4 |
| Public IPv4 addresses: the Elastic IP and the task's public IP, 3.65 each | 7.3 |
| Fargate, 0.5 vCPU and 1 GB | 18 |
| RDS `db.t4g.micro` and 20 GB gp3 | 14.3 |

`SecondIp=true` adds 3.65. Each extra task adds 18 plus 3.65 for its public IP.

**Upgrading from the ECS Express Mode template:** the parameters `VpcCidr`, `ServiceSubnetIds`
and `MaxTasks` are gone; pass `PublicSubnetIds` (the same public subnets) instead. The update keeps
the database and its data, adds the load balancer, and deletes the Express Mode service, so its
`*.ecs.<region>.on.aws` URL stops working: set up the domain first and tell people the new URL for
`web login`.

`SessionTTL` (default `8h`) is how long a sign-in lasts. `AccountNames` sets the account names. `DatabaseAuth=iam` signs the app in to the database with
IAM tokens instead of a password: the stack turns on IAM authentication, runs `bedrock-fleet-web db
setup-iam` once in a task (its log group is in the stack), and gives the task role
`rds-db:connect` on the `fleet_app` user only. With `RetainOnDelete=true` (the default), the
database has deletion protection and is snapshotted when the stack deletes it.

A database restored with `DatabaseSnapshot` keeps the master user and password it had. The stack
sets the password to its own secret (a small Lambda function, before the service starts), and
`db setup-iam` runs again, which is safe. The app's schema migrations only add tables and
columns, so an older snapshot upgrades on start. The snapshot's KMS key must still exist.

### On Kubernetes: Helm

Create a Secret with `database-url` and `session-secret`, then:

```text
$ helm install fleet deploy/helm/bedrock-fleet-web \
    --set image.tag=v1.2.3,image.digest=sha256:<digest> \
    --set existingSecret=bedrock-fleet-web \
    --set config.baseURL=https://fleet.example.com,config.bucket=bedrock-reports-111122223333,config.region=us-west-2 \
    --set 'config.globalRoles={arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*}' \
    --set ingress.enabled=true,ingress.host=fleet.example.com
```

The chart uses the [published image](#the-image). For the AWS credentials on EKS and on other clusters, see
[AWS credentials, wherever it runs](#aws-credentials-wherever-it-runs). Account names go in `config.accountNames` (quote the IDs in a values file). For
[IAM database authentication](#iam-database-authentication), set `config.databaseIAMAuth=true` and
a `database-url` without a password.
`networkPolicy.enabled=true` adds a NetworkPolicy that lets the pods out only to DNS, https (STS, S3
and SQS; `networkPolicy.httpsCIDRs` narrows it, for example to VPC endpoints) and the database
(`networkPolicy.databaseCIDRs`). `devPostgres.enabled=true` adds a throwaway PostgreSQL, for trying
the chart only. See
[`values.yaml`](deploy/helm/bedrock-fleet-web/values.yaml) for the rest.

### Environments and life cycle

`scripts/fleet-env.sh`, through `make`, sets up, installs, upgrades and tears down a dev, staging
or prod environment with every resource it uses. dev runs on a local [kind](https://kind.sigs.k8s.io)
cluster with the [Helm chart](#on-kubernetes-helm); staging and prod are the
[ECS stack](#on-aws-ecs-with-fixed-ips). Settings come from `deploy/envs/<env>.env`. For staging
and prod, copy the file outside the repository, fill it in and pass it as `ENV_FILE=`; the script
refuses the placeholders and a `PROFILE` in another account than `ACCOUNT`.

```text
$ make env-up ENV=dev PROFILE=infra-dev                  # http://localhost:8081
$ make env-up ENV=staging ENV_FILE=~/fleet/staging.env VERSION=v1.2.3
$ make env-upgrade ENV=prod ENV_FILE=~/fleet/prod.env VERSION=v1.2.3 CONFIRM=bedrock-fleet-web-prod
$ make env-teardown ENV=prod ENV_FILE=~/fleet/prod.env CONFIRM=bedrock-fleet-web-prod
```

| Phase | dev (kind) | staging, prod (ECS stack) |
| --- | --- | --- |
| `env-setup` | The kind cluster, the namespace and the profile's AWS credentials as a Secret | Checks the account: creates the ECS service-linked role if it's missing, checks the bucket's region, the subnets, the certificate, the hosted zone and the image |
| `env-install` | `helm install` of `VERSION`, with a throwaway PostgreSQL | Creates the stack at `VERSION`. prod restores its newest kept snapshot |
| `env-upgrade` | Builds or pulls `VERSION`, loads it into kind, `helm upgrade` | A change set, the preflight check, a prod snapshot, the stack update |
| `env-status` | Release, image and health | Stack status, version and image, health, kept snapshots |
| `env-uninstall` | `helm uninstall`; the cluster stays | n/a: the stack is the app |
| `env-teardown` (`env-down`) | Deletes the cluster and the local images | Deletes the stack and what it leaves behind. prod keeps a final snapshot |
| `env-up` | `env-setup`, then install or upgrade; safe to run again | The same |

**Versions.** dev builds `VERSION` (default `dev`) from the checkout; `PULL=1` pulls the release
instead. staging and prod need `VERSION` (default: the pin in the settings file, never `latest`).
The tag is resolved to its digest and deployed as `<repo>:<tag>@sha256:…`, so a moved tag can't
change what runs. Each deploy prints `old -> new`, tags the stack with the version and the image it
replaced, and rewrites the pin in your settings file. Set `IMAGE_REPO` to run a copy in ECR.

**Checks.** Every install and upgrade goes through a change set. The script aborts, and deletes the
change set, when it would replace or remove the database or another stateful resource (the Elastic
IPs, the secrets, the log group). Prod install, upgrade and teardown ask you to type the stack
name, or take `CONFIRM=<stack>`. After the update the script waits for the ECS rollout (a
circuit-breaker rollback fails loudly), then checks that `/healthz` reports the new version and
that `/readyz` is ready. The checks run from your machine, so `AllowedCidr` must admit it.

**Promotion.** With `STAGING_ENV_FILE=` set, prod takes only an image whose digest staging runs
healthy, or the image prod ran before (a rollback). `FORCE=1` skips the check.

**Rollback.** `make env-upgrade VERSION=<previous>`; every deploy prints the previous version. The
app's schema changes only add tables and columns, so the older version runs on the newer database.
If a release ever breaks the data, restore the pre-upgrade snapshot: tear down, then
`env-install RESTORE=<snapshot>`.

**Snapshots** (prod, `RETAIN_ON_DELETE=true`). They keep the sign-in audit log; the reports come
back from the bucket.

- `env-upgrade` snapshots the database first (`SNAPSHOT=0` skips it), and `env-teardown` leaves a
  final one.
- Only the newest is kept. Once a new snapshot is available, the stack's older ones are deleted;
  never before, and never snapshots the tooling didn't make (they share the `<stack>-snapshot-`
  prefix).
- `env-install` restores the newest one; `RESTORE=none` starts empty, `RESTORE=<snapshot>` picks
  one. The script prints which one it used, and keeps it on later updates, since changing it
  would replace the database.
- Rotation may delete the snapshot the running database was restored from. That's harmless until
  something forces a new database; then pass `RESTORE=<newer snapshot>`.
- `env-teardown PURGE=1` also deletes every kept snapshot, automated backup and log group. It lists
  them and asks for the stack name first.

dev and staging keep nothing: a new environment re-syncs everything from the bucket. No phase ever
changes the report bucket. `DRY_RUN=1` prints the commands that would change something instead of
running them; `make env-test` runs the script's tests with a fake `aws`.

The script uses the caller's profile. It needs:

| Phase | AWS actions |
| --- | --- |
| setup | `sts:GetCallerIdentity`, `iam:GetRole`, `iam:CreateServiceLinkedRole` (ECS, once), `s3:GetBucketLocation`, `ec2:DescribeSubnets`, `acm:DescribeCertificate`, `route53:GetHostedZone` |
| install, upgrade | `cloudformation:CreateChangeSet`, `DescribeChangeSet`, `ExecuteChangeSet`, `DeleteChangeSet`, `DescribeStacks`, `DescribeStackEvents`, `DescribeStackResources`, `DeleteStack` (a failed create), plus the actions of the stack's resources (or a CloudFormation service role); `rds:DescribeDBInstances`, `DescribeDBSnapshots`, `CreateDBSnapshot`, `DeleteDBSnapshot`, `AddTagsToResource`; `kms:DescribeKey`; `ecs:DescribeServices` |
| status | `cloudformation:DescribeStacks`, `rds:DescribeDBSnapshots` |
| teardown | `cloudformation:DeleteStack`, `DescribeStacks`, `DescribeStackResources`; `rds:DescribeDBInstances`, `ModifyDBInstance`, `DescribeDBSnapshots`, `DeleteDBSnapshot`, `DescribeDBInstanceAutomatedBackups`, `DeleteDBInstanceAutomatedBackup`; `ec2:DescribeAddresses`, `ReleaseAddress`, `DescribeNetworkInterfaces`, `DeleteNetworkInterface`; `secretsmanager:DescribeSecret`, `DeleteSecret`; `logs:DescribeLogGroups`, `DeleteLogGroup` |

There's no CI workflow yet. One would need, per environment: a GitHub environment (with required
reviewers for prod) holding the settings file's values as variables; an IAM role that GitHub's
OIDC provider may assume for that environment only, with the actions above; a concurrency group
per environment so two deploys never overlap; and manual dispatch for teardown and `PURGE=1`, with
`CONFIRM` from an input. dev and the e2e suites can run on kind in the runner.

### AWS credentials, wherever it runs

The app reads AWS credentials the standard SDK way, so give it a role with the policy from
`bedrock-fleet-web policy`, through the first of these that fits. All but the last are short-lived and
renewed by themselves; the app holds no AWS secret.

| Where | How | Set up |
| --- | --- | --- |
| ECS, Fargate | The task role | The [ECS stack](#on-aws-ecs-with-fixed-ips) makes it |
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
| `BEDROCK_FLEET_GLOBAL_ROLES` (`global_roles`) | required | IAM role ARNs of the global admins, comma-separated; `*` is allowed in the role name only. IAM user ARNs work too |
| `BEDROCK_FLEET_SESSION_SECRET`, `_FILE` | required | At least 32 bytes; seals the session cookies |
| `BEDROCK_FLEET_SESSION_TTL` (`session_ttl`) | `8h` | How long a sign-in lasts, `5m` to `168h` |
| `BEDROCK_FLEET_STS_REGIONS` (`sts_regions`) | every public and GovCloud region | The regional STS endpoints sign-in requests may use, comma-separated; `sts.amazonaws.com` is always allowed |
| `BEDROCK_FLEET_AUDIT_RETENTION` (`audit_retention`) | `365d` | How long sign-ins are kept: days (`90d`) or a duration, at least `1d`; `0` keeps them forever. Older ones are deleted every hour, in batches |
| `BEDROCK_FLEET_TRUSTED_PROXIES` (`trusted_proxies`) | | Your load balancer's or ingress controller's addresses (CIDRs or IPs, comma-separated). Only from these is `X-Forwarded-For` believed; empty never believes it |
| `BEDROCK_FLEET_QUEUE_URL` (`queue_url`) | | The event queue; else found by tag |
| `BEDROCK_FLEET_DISCOVER_QUEUE` (`discover_queue`) | `true` | Look for the tagged queue |
| `BEDROCK_FLEET_PULL_INTERVAL` (`pull_interval`) | `5m` | Pull mode's re-read; at least `30s` |
| `BEDROCK_FLEET_RESYNC_INTERVAL` (`resync_interval`) | `1h` | Event mode's safety re-read; at least `5m` |
| `BEDROCK_FLEET_LISTEN` (`listen`) | `:8080` | |
| `BEDROCK_FLEET_DEV_ROLE` (`dev_role`) | | Local sign-in as this role or IAM user ARN, instead of AWS sign-in; loopback only |
| `BEDROCK_FLEET_NOW` | | For tests only: the app's clock starts at this time (`2026-12-01T09:00:00Z` or `2026-12-01`, UTC) and logs a warning. Sign-in keeps the real clock. `bedrock-fleet` reads it too |
| `BEDROCK_FLEET_ACCOUNT_NAMES`, `_FILE` (`account_names`) | | Names shown next to account IDs, as `111122223333=Production,444455556666=Dev` (a file may put one per line, with `#` comments) |

Changing a group's readers or an account mapping takes effect within seconds in event mode
(minutes in pull mode), for people already signed in too. A change to `BEDROCK_FLEET_GLOBAL_ROLES`
takes effect when the app restarts.

## Signing in

```text
$ bedrock-fleet web login https://fleet.example.com
Signed in as arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_FleetAdmin_0a1b2c/achen@example.com
Access: global
```

`web login` (in both `bedrock-fleet` and `bedrock`) takes the URL, or `$BEDROCK_FLEET_URL`, and
the usual AWS credentials (`--profile`, or `AWS_PROFILE`; sign in to Identity Center first with
`aws sso login`). It opens the browser, which is signed in; `--no-browser` prints the link
instead, to open within 60 seconds. How it works, the way Vault and EKS check AWS identities:

1. The CLI signs an `sts:GetCallerIdentity` request with your credentials, without sending it.
   The signature also covers the app's URL, so the request is good for this app only, for a few
   minutes, once.
2. It posts the signed request to the app (`/api/login/aws`). The app checks the URL, the time
   and that it hasn't seen the request before, then sends it on to STS itself, which answers with
   your account and role. Only official STS endpoints are used (`BEDROCK_FLEET_STS_REGIONS`).
3. The app answers with a one-time code that lasts 60 seconds; the browser exchanges it for the
   session cookie at `/login/aws`.

Your AWS credentials never reach the app, and it never acts as you: the signed request can only
ask STS who you are. The app reads the bucket with its own identity. The role is that of the
session: an Identity Center user is known by the permission set's role and their session name
(usually their email), which the app shows and logs. Several people sharing one role look the same
to the app, apart from the session name they chose.

Sessions last `BEDROCK_FLEET_SESSION_TTL` (8 hours by default). Removing someone's AWS access
doesn't end a session they already have; removing their role from a mapping does, on their next
request.

### My usage

A Bedrock user who signs in with `bedrock web login <url>` lands on **My usage** (`/me`): this
month's spend, their limit and what's left, the end-of-month forecast, their status (active,
paused or not set up) and their models this month. Below are the dashboard's two charts, the same
components with the same **Cumulative**/**Daily** and **Chart**/**Table** toggles, of their own
spend only: **Spend, month over month** (this month against last, the forecast dashed, and their
limit as a red line, kept on the scale so the headroom shows) and **Monthly trend** (up to 12
months from their first, at least 6, the current one marked "so far"). When a chart has no spend in
the selected period it shows an empty state instead of inactive toggles; as soon as a day has spend,
both the chart and its table view are available. Their role must be their personal
`bedrock-user-<id>-<name>` role, in an account whose setup `<id>` reports to the fleet. They see
nothing else: other pages send them to `/me`, and `/api/…`, search, and CSV answer 403. Their
sidebar has **My usage** and the account area at its foot as for admins; **Your profile** is in
the account menu, as for every role.

My usage has the admin pages' **Month** picker, listing only months with the user's data (plus the
current month), with the same `?month=` carry-over, **↺ Current** (back to current month) button, no-data/invalid-month fallback note and, on the
1st, the previous month with a link to the current one. A past month's cards show its spend
against the month before, its days with usage, and the limit and status **now**, labelled so:
the app keeps only each setup's latest report, so it doesn't know a past month's limit or status,
and the chart draws no limit line or forecast for it. The spend chart, the models and the trend's
highlighted month follow the picked month; a month in **Monthly trend** (a bar, or a row of its
table) opens that month. If the user's setup sends fleet counts only (no per-person list in its
reports), My usage explains that per-person usage isn't available rather than reporting the role
as missing or not set up.

### Your profile

**Your profile** (`/profile`, in the account menu) shows the AWS identity you signed in with, as
STS confirmed it: the account (with its fleet name when it has one), the role or IAM user, the IAM
Identity Center permission set for an SSO role (`AWSReservedSSO_FleetAdmin_<hash>` reads
**FleetAdmin**), the session name, and the full ARN with a **Copy** button. **Session** shows when
you signed in and when the session expires, with **Sign out**.

**Your access** lists each mapping your identity matches, what it grants and why: for example
**Group admin** of `platform-team` because `arn:aws:iam::111122223333:role/fleet-platform` is a
reader of that group, or **Bedrock user** of setup `dev` because the role name starts with
`bedrock-user-dev-`. A global admin has one line, since it covers everything. Mappings are compared
with the role's IAM ARN (account and role name, not its path or session), which the page shows too.
Use it when someone can't see a setup: they send you their profile, and you see which mapping is
missing. It shows only your own identity, and never credentials or session tokens.

### First deployment, step by step

1. Pick the URL (for example `https://fleet.example.com`), and get a certificate and DNS name for
   it: an ACM certificate with the ECS stack's `DomainName` (see [What to ask IT](#what-to-ask-it)),
   or your ingress controller's TLS (for example cert-manager) with Helm.
2. Pick the global admins' role, for example the role of an Identity Center permission set
   `FleetAdmin` in the bucket's account: `arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*`.
3. Deploy with that URL as `BaseUrl` (ECS) or `config.baseURL` (Helm), and the role as
   `GlobalRoles` or `config.globalRoles`.
4. Check: `curl https://fleet.example.com/healthz`, then, with that permission set's
   credentials, `bedrock-fleet web login https://fleet.example.com`. It prints `Access: global`.
5. Add group readers (`bedrock-fleet group add --reader`) and account admins
   (`bedrock-fleet account set --role`), and tell your Bedrock users about `bedrock web login`.

**Upgrading from the OIDC preview:** the OIDC settings are gone. Remove `config.oidc`,
`config.globalIdPGroups` and `config.groupRefresh` from your Helm values (and the
`oidc-client-secret` key from the Secret), or the `Oidc*` and `GlobalIdPGroups` parameters from
the ECS stack, and set the global roles. Re-run `bedrock-fleet account set --role` for each
account admin: `_accounts/` files with IdP groups no longer grant anything. Groups' `idp_groups`
are ignored; their readers are the admins now. You can delete the OIDC client at your IdP.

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
  none). A compare month no setup in view sent usage for is skipped rather than drawn as $0, and
  a past month's setups table has no forecast column.
- **Monthly trend**: the last 12 months, the current one marked "so far" with its forecast
  remainder outlined (the whole bar outlined when there is no forecast yet). The month shown is
  the bright bar and the marked row; a bar or a row opens its month, keeping the other filters.
- **Model ranking over time**: each model's rank by spend per month or per day, as a bump chart, or
  its share or spend; hover for its spend, share and users. The charts run oldest to newest; their
  **Table** view lists the newest first: the days and months top down (with the forecast in its
  own column), and in the ranking the periods left to right, rows by the newest period's rank,
  the model column fixed while the table scrolls sideways. **Top models** lists the month's
  first five, their spend and users and their move since the month before; in a narrow window
  it drops the users column rather than cut the model names. When no setup splits its spend by
  model (bedrock-admin up to 1.6.0), both cards say so rather than rank one `(unknown)` model.
- Breakdown cards: spend **By setup** (each row links to its setup page using its display ID),
  **By product**, **By region called from** (as billed), and **By group** (for global and group
  admins), each with its change against the compare month. Each card shows the top 10 rows and
  leaves the rest behind **View all**. When no setup splits its spend by region called from, the
  region breakdown collapses to a compact one-line notice instead of an empty card. Spend outside
  any group shows as `(no group)` once there is a group.
- The setups, with their groups (for global and group admins), status, users, spend, change,
  forecast and last report; search, sort,
  CSV, and a link to each setup's page. Setups uninstalled or moved before this month are left
  out of the table, as in `fleet report`, but still count in the sums.

Filters: month, compare months, group, account, setup, product and the region called from, so the
dashboard narrows the same way as the report pages; its cards and charts link to those pages
with the filters kept. Every chart with data has a
**Table** view with the same numbers, which is also what you see without JavaScript; when a chart
has no spend or model data in the selected period, it shows an empty state instead of an all-zero
table or inactive toggles.

A setup's page (`/setups/<account>/<id>`) has its cards, its spend by day against the compare
month with the forecast days outlined, where its users call from, its models, its configuration
from the last report (version, region, models, limits, alerts, web search, e-mails, and for shared
cost exports a `Cost export:` line showing `read by <readers>` on the owner's page or
`shared with <owner>` on a reader's page) and its users,
with their regions, status, spend, share of their limit and forecast. A setup outside your scope
is a 404, the same as one that doesn't exist.

| Page | Shows | Like |
| --- | --- | --- |
| `/` | The dashboard | `fleet report` (the summary) |
| `/setups` | Each setup's latest report, with forecast and change; Reporting picks the stale ones (no report for 24 hours) | `fleet report --compare` |
| `/setups/<account>/<id>` | One setup | `fleet show <account>/<id>` |
| `/users` | Every user in your scope by default, sorted by spend (highest first), with their spend, limit and share used; narrow by group, account, setup, product, or status (active this month, paused, near limit, not set up) | `fleet report --by user --account ...` |
| `/regions` | Spend by the region users call from | `fleet report --by region` |
| `/models` | Spend per model | `fleet report --by model` |
| `/products` | Each product's active users and spend in a month | `fleet report --by product` |
| `/spend` | Spend: a chart over a table, per day of a month (`by=day`, the default, with a daily or cumulative chart) or per month over the last months (`by=month`, with the current month's forecast remainder); `/days` and `/months` redirect here with their query | `fleet report --by day`, `--by month` |
| `/groups` | Each group's configured members (linked to their setup or account), admins (readers), setups, users and current-month spend (global and group admins; always shows the current month, or the previous month on the 1st before billing, with no Month picker) | `fleet report --by group` |
| `/me` | My usage: a Bedrock user's own spend, limit, forecast, status and models (Bedrock users only) | `bedrock usage` |
| `/access` | Who may see what: the global admin roles, each group's members and IAM readers, the account admins' accounts with the roles of the whole account and of single setups, and each person's last sign-in (time and result) with a link to their sign-ins (global admins) | `fleet group list`, `fleet account list` |
| `/audit` | Sign-ins, sign-outs and denials, newest first, 100 a page (`page=`), filtered by event, role (global, group, account, Bedrock user, none), person (`person=`, the session name, usually an email) and dates (`from=`, `to=`, both included) (global admins) | |

The foot of the sidebar shows **Updated** and the time the app last loaded the reports (with the
date when it isn't today; hover it for the latest report's time). It turns amber and reads **Not
updating** when the app can't read its database or the last bucket sync failed. Below it is your
account: who you are (the session name, else the role) and your role (**Global admin**, **Group admin:** and your groups, or
**Account admin:** and your accounts, as "name (ID)" when they have a name, or `ID/setup` for one
setup). Click
it, or press Enter on it, for the account menu: the theme (**Light**, **Dark**, or **System** to
follow the browser), **Your profile**, **Docs** (this guide), the version, and **Sign out**. Esc or a click outside
closes the menu. The button next to the logo collapses the sidebar to icons; the app remembers it
in this browser. The rail keeps the freshness icon (amber when stale) and your initials, which
open the same menu.

The top bar has **Back and Forward** (`‹` `›`, when JavaScript is on) at its left start — moving
through pages you have visited in this tab without leaving the app or returning to sign-in (below
640 px wide, only Back is shown; the stack survives reloads in the same tab and clears on sign-out
or a fresh sign-in) — followed by a breadcrumb trail on deeper pages (such as
**Setups / dev** on a setup page; top-level pages leave it empty because the sidebar and heading
already name where you are). On the right sit:

- **Search** (or ⌘K on a Mac, Ctrl+K elsewhere) finds setups (by ID), accounts (by name or ID),
  users (by email) and models in your scope. Arrow keys move through the results, Enter opens one
  and Esc closes the search. A setup opens its page; an account its setups; a user the users of
  their setup with their row marked; a model the models page with its row marked. A group admin
  finds only their groups' setups, accounts and users; an account admin only their accounts' or
  setups'.
- **Needs attention**, a bell with a count, shown only when something needs it: setups with no
  report for over 24 hours, setups that still report but stopped sending daily usage (**daily
  run stopped** or **export stopped**; a stale setup is counted only as stale), paused users and
  users near their limit, in your scope. Each line opens the page that lists them, as the
  dashboard's cards do; the stopped setups are `/setups?reporting=stopped`, also the **Daily
  usage stopped** choice of the Setups page's Reporting filter.
- Your **scope**, what you see, the same on every page: **Global admin**, **Group:** and your
  group, **Account:** and your account, or **Setup:** and your setup, such as
  `Account: platform (111122223333)` or `Setup: 111122223333/dev` (with **+N** for more; hover it
  for the full list), or for a Bedrock user **Bedrock user ·** and their setup, such as
  `Bedrock user · dev`.

Below 960 px wide, the search shrinks to an icon.

Every page shows its notices the same way: in boxes right under the title and filters, above the
tables, marked **info** (for example how many removed setups are hidden), **warning** (missing
daily usage, users a report doesn't list, objects the app can't read) or **error** (a bad filter).
A notice is shown only when it applies, and there's one per cause rather than one per setup: it
gives the count and what to do, with the setups under a disclosure (such as **Which setups**),
collapsed until you open it. Notices about missing numbers can't be dismissed, so a page never
looks complete when it isn't. Setups that send
user counts only are one notice per cause on **Users**: a setup on bedrock-admin 1.6.0 or earlier
without `include_emails: true` (later releases list users by default, so its admin upgrades and
runs `apply`), or one that opted out with `include_emails: false`. Setups without the month's
usage file and setups whose daily usage stopped share one warning on the usage pages and the
dashboard, **Spend for <month> is incomplete for N setups**: under **Which, and what to do**
each setup is listed once, the stopped ones first, with why and what to do, and when any has
stopped, **Stopped setups** opens them on the Setups page. A setup's own page says it on its own. Usage counts as stopped
when the setup's daily run last wrote its file (`updated_at`) more than 2 days before the newest
file in view or, for a setup on its own, before its own latest report: its status reads **daily
run stopped**, and the notice says since when and to check the errors of the setup's daily-run
Lambda in that account, naming its CloudWatch log group. A report from a manual `apply` doesn't count as a run. When the run is
fine but the AWS cost export it reads is over 2 days older than the run (or missing altogether
more than 2 days into the month), the status reads
**export stopped**. The last charge doesn't count, so a setup with little use isn't flagged. Such
a setup has no forecast, and its days after its usage stopped show **—** rather than $0, here and
in `bedrock-fleet show`.

AWS bills each day about a day later, so on the 1st nothing of the new month is billed yet. Until
it is, the dashboard, the usage pages (products, models, regions, spend) and `/me` show the
previous month, with a muted line under the filters rather than a notice box, such as
**Showing November 2026 · December 2026's first numbers arrive on the 2nd … Show December 2026**;
a month you pick is always kept, and its empty page says when its numbers come. Set `BEDROCK_FLEET_NOW` (local runs and tests only)
to see a month boundary on any date. For a past month the dashboard's cards read **Spend**
rather than **Spend to date**, and **Setups reporting now** and **Users near limit now**, since
those come from today's reports.
Columns that need explaining have an **ⓘ** button in their header: hover or focus it (Tab) for the
column's meaning. A table's one-line total sits under its title, and an empty table says why.

Each report page takes the same filters as the CLI (account, id, group, product, call region, month,
months, sort). The month comes first on every page that shows a month. **Called from** is on the
Products and Spend pages; Regions already splits by it, and Models can't use it
because the usage files don't split models by region. Like the dashboard's, it is offered only
once some report splits spend by region (bedrock-admin releases after 1.6.0); calls from an
unknown region aren't a choice. You pick filters from lists rather than type
them: accounts (as `Name (ID)` when named), setups, products and groups come from the setups
you may see, so a group admin is offered only their groups' accounts and setups (and an account
admin only their own setups); an admin who may see only one account has no Account list (an
`account=` link still works); months are the
ones with data in your scope (plus the current month so carry-over still works before it has
numbers), newest first, shared across the dashboard, report pages and setup pages. The **Setup** list (the `id` parameter) follows the chosen account; when a setup's `bedrock.yaml` uses `-` or `_` separators (for example `rancher-qa`), pages, pickers, chips and search show that spelling while URL filters and search accept either spelling or the stripped AWS resource ID (`rancherqa`, which is also shown on the setup's page and in the AWS console),
and every list's empty choice is **All**. A list longer than 50 is a
text box that suggests the values as you type. A filter applies as soon as it changes (a text box
when you leave it or press Enter); without JavaScript, a **Show** button applies them. The URL
parameters are unchanged, so links and bookmarks with several accounts (`account=a,b`) still work.
Filters left at **All** stay out of the URL (`/audit?event=denied`, not `?event=denied&role=`).

Shared filters (`month`, `compare`, `group`, `account`, `id`, `product` and `call_region`) follow
you across pages: they stay in the URL, and every link to another page — from the sidebar, the
cards, the tables, the search and **Needs attention** — carries the ones that target page supports
(for example, **Setups** keeps `group`, `account`, `id` and `month` while dropping `product` and
`call_region`; **Groups** always lists every group in your scope without filters). The sidebar's
**Setups**, **Groups** and **Users** counts reflect the active filters too, with a tooltip
(`N of M in your scope`) showing the unfiltered total. Page-local
controls (sort order, Chart/Table view, Spend Day/Month tab, and table paging) stay on their own
page. If a carried setup or account is outside the chosen group, the page drops it with a note
rather than failing. Whenever shared filters are active, a **Filtered:** bar under the title lists
each active filter with a `×` button to remove it and a one-click **Clear filters** link that
resets every shared filter (including `month` and `compare`) back to the defaults. When you're on
another month, a **↺ Current** button joined to the Month list (named "Back to current month" for
screen readers) drops only the month while keeping the other filters. Nothing is stored in cookies
or the session: a fresh visit starts with the defaults, and links stay shareable. A month the app
can't show (not `YYYY-MM`, in the future, or older than it keeps) is dropped with a note, not
refused, and a valid month with no data in your scope falls back to the newest available month with
a note. On **Usage overview**, filtering by a group also shows a **Group** summary strip listing
that group's linked members and admins.

Global admins can also preview the exact **group admin** experience for any fleet group: click
**View as admin** on a group's row in **Groups**, or choose a group under **View as group admin**
in the account menu. Preview state is stored in the authenticated session cookie (cleared on
sign-out and fresh sign-in), narrows the session through the same server-side RBAC path as a real
group admin (hiding other groups, admin-only pages, and full IAM ARNs), logs `view-as` /
`view-as-exit` events to the audit log, and shows a persistent **Viewing as group admin of …**
banner with a one-click **Exit preview** button.
The pages have no download button; `fleet report --format csv` is the main export. For scripts,
adding `format=csv` to a report page's URL (all but `/users`) returns its table as CSV with the
same filters and order, for the signed-in user.
Only the tables' search boxes take free text. Like `fleet report`, `/setups` hides setups
uninstalled or moved before this month: that is a one-off change, so there is no option to show
them (`bedrock-fleet report --all` lists them). A setup removed this month stays, with an
`uninstalled` or `moved to <account>/<id>` status. Spend is the setup's
tracked spend from its daily usage when that is fresh, else its budgets' spend, as in the CLI. A group admin's `group` filter offers only
their own groups, and doesn't show for an admin of one group (a `group=` link still works).
Amounts show as dollars (`$1,234.56`); setup IDs, accounts, emails, regions and models stay on one
line, cut with an ellipsis when long (hover for the full text). IAM principals (users, roles and
IAM Identity Center SSO roles) show as compact labels (`name · user · account`,
`name · role · account`, or `PermissionSet (SSO) · account`); hovering shows the full ARN and
clicking copies it to the clipboard when the viewer is allowed to see that ARN (non-global admins
never see other accounts' ARNs), while CSV and JSON exports keep full ARNs. `/api/dashboard` and `/api/setups/<account>/<id>` return the pages' data as JSON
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

- Sign-in: a signed `sts:GetCallerIdentity` request (see [Signing in](#signing-in)). The app
  accepts it only for an official STS host, with an `X-Bedrock-Fleet-Server` header (covered by
  the signature) equal to its own URL, signed within 5 minutes, and once: its nonce is kept until
  it expires. The one-time code that follows lasts 60 seconds and works once. No AWS secret
  reaches the app, and its own identity has no STS rights.
- The session is an encrypted, `HttpOnly`, `SameSite=Lax` cookie (`__Host-`, `Secure` over https;
  over plain http, as on a laptop, its name has the port, so local instances don't share it) holding only the caller's account, role ARN and session name. Every page, JSON and CSV is
  filtered on the server by what that role may see, worked out again on each request from the
  current roles, groups and mappings.
- Sign-out needs a CSRF token; there's nothing else to change. Signing out from a tab opened
  before you signed in again shows **Sign out?** once more instead of signing out, since that tab
  holds the older session's token.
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
- Sign-ins, sign-outs and denials go to the audit log (`/audit`) with the role ARN, the session name, the access and the client's IP,
  and the raw addresses (the peer and any `X-Forwarded-For`) in the IP's tooltip. `X-Forwarded-For`
  is believed only when the peer is in `BEDROCK_FLEET_TRUSTED_PROXIES`, and then the app takes the
  rightmost address that isn't a trusted proxy: a client can prepend addresses but not replace the
  one your proxy added. Set it to your load balancer's addresses; left empty, the IP is the peer's,
  which behind a proxy is the proxy's. The ECS template leaves it empty: its load balancer keeps
  the client's IP. Sign-ins are kept for
  `BEDROCK_FLEET_AUDIT_RETENTION` (a year by default).

## Troubleshooting

| Symptom | Cause |
| --- | --- |
| "No access" after sign-in | The role it shows isn't in `BEDROCK_FLEET_GLOBAL_ROLES`, a group's readers or an account mapping, and isn't a Bedrock user's personal role of a setup that reports. Check that you signed in with the intended profile; **Your profile** shows the identity and what it matched |
| `web login` says the app refused the sign-in for another URL | Use the app's exact `BEDROCK_FLEET_BASE_URL` (scheme, host and port) |
| `web login` says AWS STS can't be reached | The app has no route to STS: open outbound https, or add an STS VPC endpoint |
| `web login` says the link expired | Open the printed link within 60 seconds, or run `web login` again |
| `/healthz` says `pull` with `fallback: true` | The queue is configured or tagged but the app can't read it: check the task role's SQS rights |
| `/healthz` says `degraded` | The database or the bucket can't be read; the app serves the last data it has. See the logs |
| The ECS stack fails with "Unable to assume the service linked role" | It's the account's first ECS use, so the role isn't ready yet. Run `aws iam create-service-linked-role --aws-service-name ecs.amazonaws.com` once, then deploy again |
| The ECS stack update fails with "cannot be removed while it is in the process of being added" | `SecondIp` was turned off before the second zone was ready. Wait a few minutes and deploy again |
| `https://` to the IPs or `LoadBalancerDnsName` fails the certificate check | Use the domain name; the certificate is for it only |
| A failed first create ends in `ROLLBACK_FAILED` on the database | The database has deletion protection. Turn it off (`aws rds modify-db-instance --db-instance-identifier <id> --no-deletion-protection --apply-immediately`), delete the stack, and delete the final snapshot it leaves |
