# Fleet web app guide

`bedrock-fleet-web` serves a dashboard of the fleet and the views of `bedrock-fleet report` on
the web. People sign in with the AWS identity they already have (an IAM Identity Center
permission set, a role or an IAM user) using the CLI that matches their role.

## Which `web login` command?

| Role | What you see | Command | Where to run it |
| --- | --- | --- | --- |
| **Bedrock users** | Your own usage and limit, with your personal Bedrock profile ([My usage](#my-usage) only) | `bedrock web login <url>` | Anywhere |
| **Setup admins** | Your team's setup only: its users and spend (never `/groups`) | `bedrock-admin web login <url>` | In the setup's directory, where `bedrock.yaml` is (or pass `-f <path>`) |
| **Fleet, group and account admins** | All the setups you oversee: a group's setups, a whole account, or the whole fleet (with a partial-coverage note when only some setups in an account are covered) | `bedrock-fleet web login <url>` | Anywhere |

Each command narrows the session to its own view — it never grants more access than the caller
already has, and if the caller isn't allowed that view, sign-in is denied with a hint naming the
right command rather than falling back to a broader view:

- **Setup view (`bedrock-admin web login`)**: allowed for global admins, a group reader whose group
  covers the setup, an explicit single-setup mapping (`bedrock-fleet account set <account>/<id>`),
  or an IAM role/user recorded in the setup's report by `bedrock-admin apply` (automatic after the
  first `apply` with this version, no extra configuration needed). Whole-account mappings and
  default account role patterns do not open setup view — use `bedrock-fleet web login` instead.
- **Fleet view (`bedrock-fleet web login`)**: allowed for global admins, group admins
  (`bedrock-fleet group add --reader`), explicit account/setup mappings (`bedrock-fleet account set`),
  and default account role patterns (`bedrock-fleet account default`). Apply-only setup-admin grants
  do not count for `bedrock-fleet`.
- **User view (`bedrock web login`)**: allowed for a Bedrock user's personal `bedrock-user-<id>-<name>`
  role from `bedrock setup`.
- **Older CLIs**: a CLI that doesn't send a `view` field continues to see the combined access its
  role allows (including any `apply`-recorded setup-admin grant).

[Your profile](#your-profile) shows the active session view and why. A change to a group's readers
or an account mapping applies at the app's next sync, without signing in again.

The app is read-only: it never writes to the bucket. Groups and account admins are still managed
with `bedrock-fleet group` and `bedrock-fleet account`. How it works inside:
[design.md](design.md#fleet-web-app).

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

The app shows its mode at `/healthz` (`ingest.mode`) and in its logs:

- **Event mode**: after `bedrock-fleet init --events`
  ([central admin guide](central-admin-guide.md#send-the-buckets-events-to-the-web-app)), the app
  finds the tagged queue (or set `BEDROCK_FLEET_QUEUE_URL`) and shows a new report within seconds.
  It still re-reads the bucket every hour (`BEDROCK_FLEET_RESYNC_INTERVAL`).
- **Pull mode** otherwise: it re-reads the bucket every 5 minutes (`BEDROCK_FLEET_PULL_INTERVAL`).

If the queue stops working, the app pulls (`ingest.fallback: true`) and retries the queue by
itself.

## Run it

One container image, for `linux/amd64` and `linux/arm64`, that runs on AWS, any Kubernetes or a
Docker host. Besides AWS, it needs only the database.

### The image

Releases are public on `ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3` (also `:v1.2` and
`:latest`); a commit to `main` that changes the image is `:main` and `:sha-<commit>` (commits that
touch only docs, tests, deployment files or the CLIs publish nothing). No registry credentials are
needed. The image is distroless (no shell), runs as uid 65532, and carries build provenance and an
SBOM.

Pin it by digest, so a moved tag never changes what runs. The digest is on the release's package
page, or:

```text
$ docker buildx imagetools inspect ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3 --format '{{.Manifest.Digest}}'
sha256:<digest>
```

Then use `ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web:v1.2.3@sha256:<digest>`. The host needs
egress to `ghcr.io`, or copy the image to your own registry. To build it: `make image` (tag
`bedrock-fleet-web`).

### On your machine, to try it

With SQLite and the local sign-in, which signs everyone in as one role (loopback only):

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

Open <http://localhost:8080>. Set `BEDROCK_FLEET_DEV_ROLE` to a group's reader to see what its
admins see, or to a `bedrock-user-<id>-<name>` role for My usage.

### On your machine, against a real bucket

Signed in to the central account:

```bash
make web-local PROFILE=central-admin
```

It serves <http://localhost:8080> in pull mode, reading (never writing) `bedrock-reports-<account>`
(or `BUCKET=`) into SQLite under `~/.cache/bedrock-fleet-web/`. Your current role is the global
admin (`GLOBAL_ROLES=` to change it). Sign in with real AWS sign-in:

```bash
bedrock-fleet web login http://localhost:8080 --profile central-admin
```

`PORT=` picks another port; `NOW=2026-12-01T09:00:00Z` sets the app's clock
([`BEDROCK_FLEET_NOW`](#settings)).

Without AWS, `tests/e2e/run.sh web-preview` serves a year of sample data: a global admin on
<http://127.0.0.1:8088> and a group admin on <http://localhost:8089>.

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

[`deploy/aws/bedrock-fleet-web-ecs.yaml`](deploy/aws/bedrock-fleet-web-ecs.yaml) runs the app on
Fargate behind a network load balancer with a fixed public IP (an Elastic IP) and your ACM
certificate, with RDS PostgreSQL in private subnets. It generates the database password and session
key into Secrets Manager, and its task role may only read the bucket and its events. Tasks run in
the public subnets (no NAT gateway needed) and accept connections only from the load balancer.
`StsVpcEndpoint=true` adds an STS interface endpoint. In the bucket's account and region:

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

Every create and update needs `CAPABILITY_AUTO_EXPAND` (the template uses the
`AWS::LanguageExtensions` transform).

| Parameter | Default | |
| --- | --- | --- |
| `DomainName`, `CertificateArn` | | The app's name and an ACM certificate for it in this region. The URL becomes `https://<DomainName>` |
| `HostedZoneId` | | A Route 53 zone of `DomainName`: the stack adds an alias record. Without it, ask for A records (below) |
| `BaseUrl` | `https://<DomainName>` | Only to override the URL, for example for a test through a local forward |
| `PublicSubnetIds` | | Public subnets in different zones. The load balancer's IP is in the first one |
| `SecondIp` | `false` | `true` adds the second subnet's zone with a second IP, so a zone failure doesn't take the app down. Turning it on or off keeps the first IP |
| `IpAllocationId`, `SecondIpAllocationId` | | Existing Elastic IPs to use instead of new ones, for example ones IT already allow-listed |
| `AllowedCidr` | `0.0.0.0/0` | Who may connect, for example your VPN's range |
| `TaskCount` | `1` | Tasks to run. A deploy starts the new task before stopping the old one, so one task has no downtime |
| `SessionTTL` | `8h` | How long a sign-in lasts |
| `AccountNames` | | Names shown next to account IDs, as `111122223333=Production,444455556666=Dev` |
| `AuditRetention` | `365d` | How long sign-ins are kept; `0` keeps them forever |
| `StsVpcEndpoint` | `false` | `true` adds an STS interface endpoint in the VPC |
| `DatabaseAuth` | `password` | `iam` signs in to the database with [IAM tokens](#iam-database-authentication): the stack turns on IAM authentication, runs `bedrock-fleet-web db setup-iam` once, and gives the task role `rds-db:connect` on `fleet_app` only |
| `RetainOnDelete` | `true` | `true`: the database has deletion protection and is snapshotted when the stack deletes or replaces it; the Elastic IPs and the log group are kept. `false`: deleting the stack deletes them all |
| `DatabaseSnapshot` | | Create the database from this RDS snapshot, for example a deleted stack's final one. Keep the same value on every update: changing or clearing it replaces the database |

A database restored from a snapshot gets the stack's password, and its schema upgrades on start;
the snapshot's KMS key must still exist.

Kept Elastic IPs stay right for allow-lists and DNS; release one with `aws ec2 release-address`
when it's no longer needed. Before giving an IP to DNS, pin its allocation ID (`eipalloc-...`, from
`aws ec2 describe-addresses --public-ips <ip>`) as `IP_ALLOCATION_ID` (and `SECOND_IP_ALLOCATION_ID`
with `SecondIp=true`) in your `ENV_FILE`, so a teardown and reinstall reattach the same IP. After
turning on `SecondIp`, wait a few minutes for the second IP before turning it off again, or the
update fails.

The load balancer keeps each client's IP, so the Sign-ins page shows it without
`X-Forwarded-For`. A deploy takes about two minutes and rolls back a task that never becomes ready.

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

The chart uses the [published image](#the-image). Other settings:

- AWS credentials on EKS and other clusters: [AWS credentials, wherever it runs](#aws-credentials-wherever-it-runs).
- `config.accountNames`: account names (quote the IDs in a values file).
- `config.databaseIAMAuth=true` with a `database-url` without a password:
  [IAM database authentication](#iam-database-authentication).
- `networkPolicy.enabled=true`: egress only to DNS, https (STS, S3, SQS; narrow with
  `networkPolicy.httpsCIDRs`) and the database (`networkPolicy.databaseCIDRs`).
- `devPostgres.enabled=true`: a throwaway PostgreSQL, for trying the chart only.

See [`values.yaml`](deploy/helm/bedrock-fleet-web/values.yaml) for the rest.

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

- **Versions.** dev builds `VERSION` (default `dev`) from the checkout, or pulls it with `PULL=1`.
  staging and prod need `VERSION` (default: the pin in the settings file, never `latest`). Each
  deploy pins the tag's digest, prints `old -> new`, tags the stack with the old version and
  rewrites the pin in your settings file. `IMAGE_REPO` runs a copy in ECR.
- **Checks.** Installs and upgrades go through a change set, aborted if it would replace or remove
  the database, the Elastic IPs, the secrets or the log group. prod asks you to type the stack name
  (or `CONFIRM=<stack>`). Afterwards the script waits for the rollout and checks `/healthz` and
  `/readyz` from your machine, so `AllowedCidr` must admit it.
- **Promotion.** With `STAGING_ENV_FILE=`, prod takes only an image staging runs healthy, or the
  one prod ran before. `FORCE=1` skips the check.
- **Rollback.** `make env-upgrade VERSION=<previous>`: an older version runs on a newer database.
  If a release breaks the data, tear down and `env-install RESTORE=<pre-upgrade snapshot>`.
- **Snapshots** (prod, `RETAIN_ON_DELETE=true`) keep the sign-in audit log; the reports come back
  from the bucket. `env-upgrade` snapshots first (`SNAPSHOT=0` skips it) and `env-teardown` leaves a
  final one. Only the newest of the tooling's snapshots (`<stack>-snapshot-*`) is kept.
  `env-install` restores it (`RESTORE=none` starts empty, `RESTORE=<snapshot>` picks one) and keeps
  that value on later updates. If something ever forces a new database after rotation deleted that
  snapshot, pass `RESTORE=<newer snapshot>`. `env-teardown PURGE=1` also deletes the kept
  snapshots, automated backups and log groups, after asking.

dev and staging keep nothing: a new environment re-syncs from the bucket. No phase changes the
report bucket. `DRY_RUN=1` prints the changing commands instead of running them; `make env-test`
runs the script's tests with a fake `aws`.

<details>
<summary>AWS actions the script needs (the caller's profile)</summary>

| Phase | AWS actions |
| --- | --- |
| setup | `sts:GetCallerIdentity`, `iam:GetRole`, `iam:CreateServiceLinkedRole` (ECS, once), `s3:GetBucketLocation`, `ec2:DescribeSubnets`, `acm:DescribeCertificate`, `route53:GetHostedZone` |
| install, upgrade | `cloudformation:CreateChangeSet`, `DescribeChangeSet`, `ExecuteChangeSet`, `DeleteChangeSet`, `DescribeStacks`, `DescribeStackEvents`, `DescribeStackResources`, `DeleteStack` (a failed create), plus the actions of the stack's resources (or a CloudFormation service role); `rds:DescribeDBInstances`, `DescribeDBSnapshots`, `CreateDBSnapshot`, `DeleteDBSnapshot`, `AddTagsToResource`; `kms:DescribeKey`; `ecs:DescribeServices` |
| status | `cloudformation:DescribeStacks`, `rds:DescribeDBSnapshots` |
| teardown | `cloudformation:DeleteStack`, `DescribeStacks`, `DescribeStackResources`; `rds:DescribeDBInstances`, `ModifyDBInstance`, `DescribeDBSnapshots`, `DeleteDBSnapshot`, `DescribeDBInstanceAutomatedBackups`, `DeleteDBInstanceAutomatedBackup`; `ec2:DescribeAddresses`, `ReleaseAddress`, `DescribeNetworkInterfaces`, `DeleteNetworkInterface`; `secretsmanager:DescribeSecret`, `DeleteSecret`; `logs:DescribeLogGroups`, `DeleteLogGroup` |

</details>

#### Automated production deploys (GitHub Actions)

`.github/workflows/deploy-prod.yml` triggers automatically on `push` of `v*` release tags
(`vX.Y.Z`; prerelease tags such as `v2.2.0-rc.1` are skipped), and also supports manual
`workflow_dispatch` runs for re-deploys or rollbacks (`version`, optional `snapshot` default
`true`). It triggers on tag pushes rather than `release: [published]` because `release.yml`
publishes releases with `GITHUB_TOKEN` (GoReleaser), and GitHub Actions suppresses downstream
workflow triggers from `GITHUB_TOKEN`-created events.

- **OIDC and GitHub environment.** The workflow uses the `production` GitHub environment and
  assumes a least-privilege AWS IAM role via GitHub OIDC
  (`token.actions.githubusercontent.com`, restricted to `aud: sts.amazonaws.com` and
  `sub: repo:<owner>/<repo>:environment:production`, or
  `repo:<org>@<org-id>/<repo>@<repo-id>:environment:production` when GitHub immutable OIDC
  subjects are enabled on the repository). No static AWS keys are stored in GitHub.
  Two secrets on the `production` environment configure the deploy:
  - `AWS_DEPLOY_ROLE_ARN` — the IAM role ARN (for example
    `arn:aws:iam::111122223333:role/bedrock-fleet-web-prod-deploy`).
  - `PROD_ENV_FILE` — the environment settings file with `PROFILE=` and `VERSION=` left empty
    (the workflow supplies ambient OIDC credentials and the release tag).
- **Scoped deploy-role permissions.** In addition to the upgrade actions listed above (scoped to
  the production stack, ECR repository, RDS instance/snapshots, ECS resources, NLB, SGs, IAM
  roles, secrets, and log group), CloudFormation updates on the ECS template require:
  - `cloudformation:CreateChangeSet` on
    `arn:aws:cloudformation:<region>:aws:transform/LanguageExtensions` (the template uses
    `Transform: AWS::LanguageExtensions`).
  - `secretsmanager:GetSecretValue` scoped to the stack's `DatabaseSecret` (CloudFormation
    resolves `{{resolve:secretsmanager:...}}` on the `Database` resource during updates).
  - Tag and untag actions on every taggable stack resource (`ecs:TagResource`/`UntagResource`,
    `rds:AddTagsToResource`/`RemoveTagsFromResource`, `ec2:CreateTags`/`DeleteTags` including the
    stack's Elastic IP, `elasticloadbalancing:AddTags`/`RemoveTags`, `iam:TagRole`/`UntagRole`,
    `secretsmanager:TagResource`/`UntagResource`, `logs:TagResource`/`UntagResource`), because
    `fleet-env.sh` updates stack-level `bedrock-fleet:version` and `bedrock-fleet:previous-image`
    tags on every upgrade.
- **Flow.** The job waits for the matching GHCR image (`crane digest`, up to 10 minutes while
  `image.yml` builds in parallel), copies it to ECR when `IMAGE_REPO` is an ECR repository, and
  runs `scripts/fleet-env.sh upgrade prod`.
- **Resource bounds.** Pre-upgrade RDS snapshots rotate automatically in `fleet-env.sh` (only the
  newest `<stack>-snapshot-*` is kept). Attach an ECR lifecycle policy on the `bedrock-fleet-web`
  repository to expire untagged images after 1 day and keep only the latest 10 images.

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
`postgres://fleet_app@fleet.abc123.us-west-2.rds.amazonaws.com:5432/fleet?sslmode=require`.
Password URLs keep working everywhere else.

## Settings

Environment variables, or a YAML file named by `BEDROCK_FLEET_CONFIG` (the keys in brackets);
variables win. Secrets come only from variables, or from a file with `_FILE`.

| Variable | Default | |
| --- | --- | --- |
| `BEDROCK_FLEET_BASE_URL` (`base_url`) | required | The app's external URL; https outside a loopback address |
| `BEDROCK_FLEET_BUCKET` (`bucket`) | required | The report bucket |
| `BEDROCK_FLEET_REGION` (`region`) | `AWS_REGION` | The bucket's region; required when the SDK has no region |
| `BEDROCK_FLEET_DATABASE_URL`, `_FILE` (`database_url`) | required | `postgres://USER@HOST:5432/DB?sslmode=require` or `sqlite:PATH` |
| `BEDROCK_FLEET_DATABASE_PASSWORD`, `_FILE` | | Added to a postgres URL without one |
| `BEDROCK_FLEET_DATABASE_IAM_AUTH` (`database_iam_auth`) | `false` | Sign in to RDS or Aurora PostgreSQL with IAM tokens, no password (see [IAM database authentication](#iam-database-authentication)) |
| `BEDROCK_FLEET_GLOBAL_ROLES` (`global_roles`) | required, unless `DEV_ROLE` | IAM role ARNs of the global admins, comma-separated; `*` is allowed in the role name only. IAM user ARNs work too |
| `BEDROCK_FLEET_SESSION_SECRET`, `_FILE` | required | At least 32 bytes; seals the session cookies |
| `BEDROCK_FLEET_SESSION_TTL` (`session_ttl`) | `8h` | How long a sign-in lasts, `5m` to `168h` |
| `BEDROCK_FLEET_STS_REGIONS` (`sts_regions`) | every public and GovCloud region | The regional STS endpoints sign-in requests may use, comma-separated; `sts.amazonaws.com` is always allowed |
| `BEDROCK_FLEET_AUDIT_RETENTION` (`audit_retention`) | `365d` | How long sign-ins are kept: days (`90d`) or a duration, at least `1d`; `0` keeps them forever |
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

`web login` (in `bedrock-fleet`, `bedrock-admin`, and `bedrock`) takes the URL, or
`$BEDROCK_FLEET_URL`, and the usual AWS credentials (`--profile` or `AWS_PROFILE`; `bedrock-admin`
also honors `-f` / `bedrock.yaml`; for Identity Center, `aws sso login` first). It opens a
signed-in browser; `--no-browser` prints the link instead, to open within 60 seconds.

Each CLI opens only the view for its role (see [Which `web login` command?](#which-web-login-command)):

- `bedrock-fleet web login` opens all the setups you oversee: a group's setups, a whole account
  (explicit or default account role), or the whole fleet (if an account admin's grants cover only
  some setups in an account, those setups are shown with a note:
  `You can see N of M setups in this account.`).
- `bedrock-admin web login` opens your team's setup only (from `bedrock.yaml`, hiding group pages).
  Run it in the setup's directory (or pass `-f <path>`); without a `bedrock.yaml` it exits with an
  error directing you to a setup directory or `bedrock-fleet web login`. Setup admins need no extra
  configuration after their first `bedrock-admin apply` with this version. Narrowing to one setup is
  a view filter, not a security boundary, when several teams share one role.
- `bedrock web login` opens [My usage](#my-usage) for your personal `bedrock-user-<id>-<name>`
  role.

The CLI signs an `sts:GetCallerIdentity` request for this app's URL only, without sending it, and
the app asks STS who you are with it. The requested view is sent as an unsigned JSON field alongside
the signed request — it can only narrow access, never add to it, so older servers ignore it cleanly. Your AWS credentials never reach the app, and it can't act as
you (see [Security](#security)). An Identity Center user is known by the permission set's role and
their session name (usually their email), which the app shows and logs; people sharing one role
differ only by session name.

Sessions last `BEDROCK_FLEET_SESSION_TTL` (8 hours by default). Removing someone's AWS access
doesn't end their session; removing their role from a mapping does, on their next request.

## First deployment, step by step

1. Pick the URL (for example `https://fleet.example.com`), and get a certificate and DNS name for
   it: an ACM certificate with the ECS stack's `DomainName` (see [What to ask IT](#what-to-ask-it)),
   or your ingress controller's TLS (for example cert-manager) with Helm.
2. Pick the global admins' role, for example the role of an Identity Center permission set
   `FleetAdmin` in the bucket's account: `arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*`.
3. Deploy with that URL as `BaseUrl` (ECS) or `config.baseURL` (Helm), and the role as
   `GlobalRoles` or `config.globalRoles`.
4. Check: `curl https://fleet.example.com/healthz`, then, with that permission set's
   credentials, `bedrock-fleet web login https://fleet.example.com`. It prints `Access: global`.
5. Add group readers (`bedrock-fleet group add --reader`), default account-admin roles
   (`bedrock-fleet account default --role`) or explicit account admins
   (`bedrock-fleet account set --role`), and tell your Bedrock users about `bedrock web login`.

## Pages

Each report page matches a `bedrock-fleet report` view, with the same numbers:

| Page | Shows | Like |
| --- | --- | --- |
| `/` | The [dashboard](#dashboard) | `fleet report` (the summary) |
| `/setups` | Each setup's latest report, with forecast and change. **Reporting** picks the stale ones (no report for 24 hours) or those whose daily usage stopped | `fleet report --compare` |
| `/setups/<account>/<id>` | [One setup](#a-setups-page) | `fleet show <account>/<id>` |
| `/users` | Every user in your scope, highest spend first, with spend, limit and share used; narrow by group, account, setup, product or status (active this month, paused, near limit, not set up) | `fleet report --by user --account ...` |
| `/regions` | Spend by the region users call from | `fleet report --by region` |
| `/models` | Spend per model | `fleet report --by model` |
| `/products` | Each product's active users and spend in a month | `fleet report --by product` |
| `/spend` | Spend per day of a month (`by=day`, the default; daily or cumulative chart) or per month (`by=month`, with the current month's forecast). `/days` and `/months` redirect here | `fleet report --by day`, `--by month` |
| `/groups` | Each group's members (linked), admins (readers), setups, users and spend. Always the current month (the previous one on the 1st), no Month picker. Global and group admins | `fleet report --by group` |
| `/me` | [My usage](#my-usage) (Bedrock users only) | `bedrock usage` |
| `/profile` | [Your profile](#your-profile) | |
| `/access` | Who may see what: global admin roles, default account-admin role patterns, each group's members and readers, account admins of whole accounts and single setups, and each person's last sign-in with a link to their sign-ins (global admins) | `fleet group list`, `fleet account list` |
| `/audit` | Sign-ins, sign-outs, denials and [view-as](#view-as-group-admin) events, newest first, 100 a page (`page=`); filter by event, role, person (`person=`, the session name) and dates (`from=`, `to=`, inclusive) (global admins) | |

Charts and the access and audit pages are web-only; changes (groups, account admins) stay in the
CLI.

### Dashboard

**Cards** (each opens the page behind its number, keeping the group and product filters):

| Card | Shows | Opens |
| --- | --- | --- |
| Spend to date | Against the same day of the compare month | `/setups` by spend |
| Forecast | End of month, against the compare month's total | `/setups` by forecast |
| Active users | This month | `/users?status=active` |
| Setups reporting | And how many are stale | `/setups`, oldest report first; "N stale": `/setups?reporting=stale` |
| Users near limit | At least 80% of each user's own limit, or paused; split by group (the first three, then "+N more"), or by setup without groups | `/users?status=paused,near`, highest share first |

For an earlier month the cards read **Spend**, **Setups reporting now** and **Users near limit
now** (those come from today's reports), and only the spend card links, to that month's days.

**Charts** (each has a **Table** view with the same numbers, newest first, which is also what you
see without JavaScript; with no data, an empty state):

- **Spend, month over month**: by day of month, cumulative or daily, with the forecast dashed and a
  line per compare month (up to 12; the first is the one the cards compare with, the previous month
  by default, `compare=none` for none). A compare month without usage is skipped, not drawn as $0.
- **Monthly trend**: the last 12 months, the current one "so far" with its forecast outlined. A bar
  or row opens its month.
- **Model ranking over time**: each model's rank per month or day (a bump chart), or its share or
  spend; hover for details. **Top models** lists the month's first five with spend, users and
  their move since the month before. Without per-model data (bedrock-admin 1.6.0 and earlier),
  both say so.

**Breakdowns**: **By setup** (linked to the setup's page), **By product**, **By region called
from** (as billed; a one-line notice when no setup splits by region) and **By group** (global and
group admins; `(no group)` for the rest). Each shows the change against the compare month and its
top 10, with **View all**.

**Setups**: groups, status, users, spend, change, forecast (current month only) and last report,
with search, sort and CSV (for global and group admins, the CSV also includes a `LAST APPLIED BY`
column for setups covered by global or group access). Setups removed before this month are left out,
but count in the sums. Filtering by one group adds a strip with its members and admins.

### A setup's page

`/setups/<account>/<id>` has its cards, spend by day against the compare month (forecast
outlined), where its users call from, its models, and its configuration from the last report:
version, region, `models:` plus a collapsible **Baseline (N)** list of the version's built-in
baseline models (`Baseline: not reported` for older reports), limits, alerts, web search, e-mails,
and for a shared cost export `Cost export: read by <readers>` (on the owner's page) or `shared with
<owner>` (on a reader's). Global admins also get a **Fields / YAML** toggle on the Configuration
card showing the read-only `bedrock.yaml` snapshot as last applied (with timestamp and Copy button;
emails redacted when `include_emails: false`). Group admins, account admins, setup admins and
Bedrock users never see the YAML snapshot in HTML or JSON responses (it is stripped server-side).
For global and group admins (on setups covered by global or group access when `include_emails` is
on), it also shows a **Last applied by** table listing up to 5 recent callers of `bedrock-admin
apply`/`move`/`uninstall` (session/user identity, role/principal, account, time and CLI version;
informational only, never used for access decisions). Account admins, setup admins and Bedrock users
never see `applied_by` in HTML, JSON or CSV responses (it is stripped server-side).
Then its users, with their regions, status, spend, monthly limit (marking per-user overrides with a
`custom` badge), share of their limit and forecast. A setup outside your scope is a 404, like one
that doesn't exist.

### My usage

A Bedrock user who signs in with `bedrock web login <url>` lands on **My usage** (`/me`): their
spend this month, limit and what's left, end-of-month forecast, status (active, paused or not set
up) and models. Below are the dashboard's two charts for their own spend: **Spend, month over
month** (with their limit as a red line) and **Monthly trend** (6 to 12 months).

Their role must be their personal `bedrock-user-<id>-<name>` role, in an account whose setup `<id>`
reports to the fleet. Every other page sends them to `/me`, and `/api/…`, search and CSV answer
403.

The **Month** picker works as on the admin pages. For a past month the limit and status are
**now** (the app keeps only the latest report), with no limit line or forecast. If the setup sends
counts only (`include_emails: false`, or bedrock-admin 1.6.0 and earlier), the page says
per-person usage isn't available.

### Your profile

**Your profile** (`/profile`, in the account menu, for everyone signed in) shows the identity STS
confirmed: the account (and its fleet name), the role or IAM user, the Identity Center permission
set (`AWSReservedSSO_FleetAdmin_<hash>` reads **FleetAdmin**), the session name, the full ARN
(**Copy**), and when the session started and expires (**Sign out**).

**Your access** shows the session's active view (for example `setup 111122223333/dev`, `fleet`,
or `user`) and lists each mapping the identity matches and why, for example **Group admin** of
`platform-team` because `arn:aws:iam::111122223333:role/fleet-platform` is a reader, or **Bedrock
user** of setup `dev` because the role name starts with `bedrock-user-dev-`. Mappings compare the
role's IAM ARN (account and role name, not path or session), which the page shows too. When
someone can't see a setup, ask for their profile to see which mapping is missing. It never shows
credentials.

### Sidebar and top bar

**Sidebar**:

- **Setups**, **Groups** and **Users** show counts that follow the active filters; hover for
  `N of M in your scope`.
- At its foot, **Updated** and when the app last loaded the reports (hover for the latest report's
  time). It turns amber, **Not updating**, when the database or the last bucket sync fails.
- Below it, your account: session name (else role) and role (**Global admin**, **Group admin:**
  and groups, **Account admin:** and whole accounts as "name (ID)", **Setup:** and `ID/setup`). It opens the account
  menu: theme (**Light**, **Dark**, **System**), **View as group admin** (global admins),
  **Your profile**, **Copy ARN**, **Docs** (this guide), the version and **Sign out**.
- The button next to the logo collapses the sidebar to icons, remembered in this browser.

**Top bar**:

- **‹ ›** go back and forward through pages visited in this tab (only **‹** below 640 px), then a
  breadcrumb on deeper pages (**Setups / dev**).
- **Search** (⌘K or Ctrl+K; an icon below 960 px) finds setups by ID, accounts by name or ID,
  users by email, and models, in your scope. A user opens their setup's users with their row
  marked; a model the models page with its row marked.
- **Needs attention** (a bell with a count, only when needed): stale setups, setups whose daily
  usage stopped (a stale one counts only as stale), paused users and users near their limit. Each
  line opens the list, for stopped setups `/setups?reporting=stopped` (the Reporting filter's
  **Daily usage stopped**).
- Your **scope**: **Global admin**, **Group:** `team-a`, **Account:** `platform (111122223333)`,
  **Setup:** `111122223333/dev` (with **+N** for more; hover for all), or **Bedrock user ·**
  `dev`.

### Notices

- Boxes under the title and filters: **info** (for example a filter that matched nothing),
  **warning** (missing daily usage, users a report doesn't list, unreadable objects) or **error**
  (a bad filter).
- One per cause, not per setup: the count and what to do, with the setups under a collapsed
  disclosure (**Which setups**). Notices about missing numbers can't be dismissed.
- **Users** has one notice per reason a setup sends counts only: bedrock-admin 1.6.0 or earlier
  without `include_emails: true` (upgrade and `apply`), or `include_emails: false` (its admin's
  choice).
- The dashboard and usage pages share one warning, **Spend for <month> is incomplete for N
  setups**, for setups without the month's usage or whose usage stopped. **Which, and what to do**
  lists each, stopped ones first, and **Stopped setups** opens them on the Setups page. A setup's
  page says it on its own.
- A setup whose usage stopped reads **daily run stopped** or **export stopped**; the notice says
  since when and which CloudWatch log group to check. What they mean and what to do:
  [Stale and stopped setups](central-admin-guide.md#stale-and-stopped-setups). Such a setup has no
  forecast, and its days after the stop show **—** rather than $0.
- Columns that need explaining have an **ⓘ** in their header (hover or Tab). A table's total sits
  under its title, and an empty table says why.

AWS bills a day late, so on the 1st nothing of the new month is billed. Until it is, the
dashboard, usage pages and `/me` show the previous month with a muted line such as **Showing
November 2026 · December 2026's first numbers arrive on the 2nd … Show December 2026**. A month you
pick is always kept. `BEDROCK_FLEET_NOW` (local runs and tests only) shows a month boundary on any
date.

### Filters

- **The same as the CLI**: month (first on every page that has one), compare months, group,
  account, setup (`id`), product and **Called from** (`call_region`). Called from is on the
  dashboard, Products and Spend (Regions already splits by it; Models can't), once some report
  splits by region (bedrock-admin after 1.6.0).
- **Lists, not free text**, from what you may see: accounts as `Name (ID)`, setups (following the
  account), products, groups, and months with data (plus the current one), newest first. A group
  admin of one group has no Group list, and an admin of one account no Account list (`group=` and
  `account=` links still work). The empty choice is **All**; a list over 50 is a text box with
  suggestions. Only the tables' search boxes take free text.
- **Setup IDs** show as in `bedrock.yaml` (`rancher-qa`). Filters and search also accept the other
  separator or the AWS resource ID without separators (`rancherqa`, shown on the setup's page).
- **Applying**: a filter applies when it changes (a text box on Enter or leaving it); without
  JavaScript, press **Show**. Filters at **All** stay out of the URL; `account=a,b` works.
- **Carried across pages**: `month`, `compare`, `group`, `account`, `id`, `product` and
  `call_region` stay in the URL and every link (sidebar, cards, tables, search, Needs attention)
  carries what the target supports; for example **Setups** keeps `group`, `account`, `id` and
  `month`, and **Groups** takes none. Sort, Chart/Table, the Spend Day/Month tab and paging stay on
  their page. A carried setup or account outside the chosen group is dropped with a note.
- **Filtered:** under the title lists each active filter with **×**, and **Clear filters** resets
  them all (month and compare too). **↺ Current**, next to the Month list, drops only the month.
- **Nothing is stored**: a fresh visit starts with the defaults, and links are shareable. A month
  the app can't show (not `YYYY-MM`, future, or too old) is dropped with a note; one without data
  in your scope falls back to the newest month with data.

Setups uninstalled or moved before this month are always hidden, as in `fleet report`
(`bedrock-fleet report --all` lists them). One removed this month stays, with status `uninstalled`
or `moved to <account>/<id>`. Spend is tracked spend from daily usage when fresh, else budgets'
spend, as in the CLI.

### Sorting, CSV and JSON

- Click a column header to sort by it, again to flip. It's in the URL (`sort=<column>&dir=asc|desc`)
  and works without JavaScript. `sort` is the header in lower case, spaces as dashes, without units
  (`spend`, `set-up`, `region`, `vs` for the change); an unknown one is a 400 listing the columns.
- Numbers sort largest first, text A to Z; empty cells (`-`) last; ties keep the page's order.
  **Active** (`3/9`) sorts by active users.
- `/setups` and `/users` sort by spend by default, and `/setups` takes the CLI's `--sort` keys
  (`spend`, `forecast`, `set-up`, `onboarded`). Day and month tables list the newest first
  (`sort=date&dir=asc` or `sort=month&dir=asc` for oldest first). The dashboard's setups, a
  setup's users, and the access and audit tables sort in the page.
- No download button: `fleet report --format csv` is the main export. For scripts, add
  `format=csv` to a report page's URL (all but `/users`), with the same filters and order.
- `/api/dashboard` and `/api/setups/<account>/<id>` return the pages' data as JSON, and
  `/api/search` the search index, for the signed-in user; signed out, they answer 401.

### How values show

- Amounts as dollars (`$1,234.56`). Setup IDs, accounts, emails, regions and models stay on one
  line, cut with an ellipsis (hover for the full text).
- IAM principals show as chips: `name · user · account`, `name · role · account`, or
  `PermissionSet (SSO) · account`. Hover shows the full ARN and a click copies it, where you may see
  it (non-global admins never see other accounts' ARNs). CSV and JSON keep full ARNs.

### View as group admin

A global admin can see exactly what a group's admins see: **View as admin** on the group's row in
**Groups**, or **View as group admin** in the account menu. Other groups, admin-only pages and
out-of-scope ARNs are hidden, a **Viewing as group admin of …** banner shows with **Exit preview**, and the
audit log records `view-as` and `view-as-exit`. Signing out ends it.

### Health

Without signing in, for load balancers and monitoring:

- `/readyz`: 200 once the app has data to serve, else 503.
- `/healthz`: 200 while the process runs, with `status` `ok` or `degraded` (the database or the
  last sync failed), the ingest mode and the last sync's time. No account IDs, queue URLs or
  errors; those are in the logs.

## Security

- **Sign-in**: the app accepts a signed `sts:GetCallerIdentity` request only for an official STS
  host (`BEDROCK_FLEET_STS_REGIONS`), signed for its own URL (`X-Bedrock-Fleet-Server`) within 5
  minutes, and once. The one-time code that follows lasts 60 seconds and works once. No AWS secret
  reaches the app, and its own identity needs no STS rights.
- **Session**: an encrypted, `HttpOnly`, `SameSite=Lax`, `Secure` (over https) cookie with only
  the account, role ARN and session name. Every page, JSON and CSV is filtered on the server by
  what that role may see now. Sign-out needs a CSRF token; a tab opened before your latest sign-in
  asks **Sign out?** again.
- **Pages** load nothing from other origins, under a strict Content-Security-Policy. CSV cells
  that start like a formula (`=`, `+`, `-`, `@`) get a leading `'`.
- **Audit**: sign-ins, sign-outs and denials go to `/audit` with the role ARN, session name, access
  and client IP (raw addresses in its tooltip), kept for `BEDROCK_FLEET_AUDIT_RETENTION` (a year).
  `X-Forwarded-For` is believed only from `BEDROCK_FLEET_TRUSTED_PROXIES`, taking the rightmost
  untrusted address; set it to your load balancer's addresses, or the IP is the proxy's. The ECS
  stack leaves it empty: its load balancer keeps the client's IP.
- **Logo**: the SUSE chameleon (from `https://www.suse.com/siteassets/layout/suse-white-logo-green.svg`
  and `https://static.scc.suse.com/assets/landing/chameleon-….svg`, unchanged), a trademark of
  SUSE LLC used under the [SUSE brand guidelines](https://brand.suse.com/suse-logo). To rebrand,
  replace `internal/fleetweb/web/static/suse-chameleon-*.svg`.

How these work (headers, caching, the bundled Apache ECharts): [design.md](design.md#fleet-web-app).

## Troubleshooting

| Symptom | Cause |
| --- | --- |
| "No access" after sign-in | The role it shows isn't in `BEDROCK_FLEET_GLOBAL_ROLES`, a group's readers or an account mapping, and isn't a Bedrock user's personal role of a setup that reports. Check that you signed in with the intended profile; **Your profile** shows the identity and what it matched |
| `web login` says the app refused the sign-in for another URL | Use the app's exact `BEDROCK_FLEET_BASE_URL` (scheme, host and port) |
| `web login` says AWS STS can't be reached | The app has no route to STS: open outbound https, or add an STS VPC endpoint |
| `web login` says the link expired | Open the printed link within 60 seconds, or run `web login` again |
| `/healthz` says `pull` with `fallback: true` | The queue is configured or tagged but the app can't read it: check the task role's SQS rights |
| `/healthz` says `degraded` | The database or the bucket can't be read; the app serves the last data it has. See the logs |
| A setup is missing or stale in the fleet view | Check `/healthz` (`data_as_of`, `ingest.mode`, `ingest.last_sync`) and the central bucket policy; ask the setup admin to run `bedrock-admin doctor`. See [Troubleshooting central reporting](admin-guide.md#troubleshooting-central-reporting) |
| The ECS stack fails with "Unable to assume the service linked role" | It's the account's first ECS use, so the role isn't ready yet. Run `aws iam create-service-linked-role --aws-service-name ecs.amazonaws.com` once, then deploy again |
| The ECS stack update fails with "cannot be removed while it is in the process of being added" | `SecondIp` was turned off before the second zone was ready. Wait a few minutes and deploy again |
| `https://` to the IPs or `LoadBalancerDnsName` fails the certificate check | Use the domain name; the certificate is for it only |
| A failed first create ends in `ROLLBACK_FAILED` on the database | The database has deletion protection. Turn it off (`aws rds modify-db-instance --db-instance-identifier <id> --no-deletion-protection --apply-immediately`), delete the stack, and delete the final snapshot it leaves |
