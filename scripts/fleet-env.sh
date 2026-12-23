#!/usr/bin/env bash
# Runs the life cycle of a bedrock-fleet-web environment, with every resource it uses:
#
#   scripts/fleet-env.sh <phase> dev|staging|prod          (make env-<phase> ENV=...)
#
# phase      dev (a local kind cluster)                  staging, prod (the ECS stack)
# setup      the cluster, namespace and AWS credentials  checks the account: the ECS service-linked
#                                                        role, certificate, zone, subnets, bucket, image
# install    helm install of VERSION                     creates the stack at VERSION; prod restores
#                                                        the newest kept snapshot of the database
# upgrade    helm upgrade to VERSION                     change set, check, prod snapshot, update
# status     release, image and health                   stack, version, health, kept snapshots
# uninstall  helm uninstall (the cluster stays)          n/a: the stack is the app
# teardown   deletes the cluster                         deletes the stack and what it leaves behind;
#                                                        prod keeps a final database snapshot
# up         setup, then install or upgrade (idempotent)        down  the same as teardown
#
# Settings come from deploy/envs/<env>.env, or ENV_FILE=<file>; values set in the environment win.
#   VERSION=<tag>             the image to run. dev: default dev, built from this checkout (PULL=1
#                             pulls the release instead). staging/prod: required, default the
#                             settings' pin, never latest; deployed as <repo>:<tag>@<digest>
#   CONFIRM=<stack>           prod install, upgrade and teardown, and PURGE (else typed at a prompt)
#   STAGING_ENV_FILE=<file>   prod: takes only an image that staging runs healthy, or the one it
#                             replaced (a rollback); FORCE=1 skips the check
#   SNAPSHOT=0                prod upgrade: no snapshot of the database first
#   RESTORE=none|<snapshot>   install, a new stack: start empty, or restore this snapshot
#   PURGE=1                   teardown: also delete every kept snapshot, backup and log group
#   DRY_RUN=1                 print the commands that change something instead of running them
# An environment that keeps data (RETAIN_ON_DELETE=true, prod) keeps only its newest snapshot:
# once a new one is available, the older ones of the stack go. The report bucket is never touched.

# The settings are read into variables by load, which shellcheck can't follow; the leftovers files
# hold IDs without spaces, one per line.
# shellcheck disable=SC2153,SC2013
set -euo pipefail
cd "$(dirname "$0")/.."

usage() { awk 'NR>1 && /^#/ {sub(/^# ?/, ""); print; next} NR>1 {exit}' "$0" >&2; exit 2; }
die() { echo "error: $*" >&2; exit 1; }
say() { echo "==> $*" >&2; }

[[ $# -eq 2 ]] || usage
phase=$1 env=$2
[[ $phase == down ]] && phase=teardown
[[ " setup install upgrade status uninstall teardown up " == *" $phase "* ]] || usage
[[ $env == dev || $env == staging || $env == prod ]] || usage

# run prints and runs a command that changes something; with DRY_RUN=1 it only prints it.
run() {
	echo "+ $*" >&2
	dry || "$@"
}
dry() { [[ ${DRY_RUN:-} == 1 ]]; }

# load reads KEY=VALUE lines (no shell evaluation) into variables, unless the environment has them.
load() {
	local file=$1 line key value
	[[ -f $file ]] || die "no settings file $file"
	while IFS= read -r line || [[ -n $line ]]; do
		[[ $line =~ ^([A-Z_]+)=(.*)$ ]] || continue
		key=${BASH_REMATCH[1]} value=${BASH_REMATCH[2]}
		value=$(sed -E 's/[[:space:]]+#.*$//; s/^[[:space:]]+//; s/[[:space:]]+$//' <<<"$value")
		value=${value#\"} value=${value%\"}
		[[ -n ${!key:-} ]] || printf -v "$key" '%s' "$value"
	done <"$file"
}

need() {
	local c
	for c in "$@"; do command -v "$c" >/dev/null || die "$c is not installed"; done
}

settings=${ENV_FILE:-deploy/envs/$env.env}
load "$settings"
PROFILE=${PROFILE:-${AWS_PROFILE:-}}
CLUSTER=${CLUSTER:-bedrock-fleet-dev} PORT=${PORT:-8081} POLL=${POLL:-5}
REPO=${IMAGE_REPO:-ghcr.io/suse/bedrock-toolkit/bedrock-fleet-web}
if [[ $env != dev || " setup install upgrade up " == *" $phase "* ]] && [[ $env/$phase != */uninstall ]]; then
	if [[ -n $PROFILE ]]; then
		export AWS_PROFILE=$PROFILE
	elif [[ -z ${AWS_ACCESS_KEY_ID:-} || -z ${AWS_SECRET_ACCESS_KEY:-} ]] && [[ -z ${AWS_WEB_IDENTITY_TOKEN_FILE:-} ]]; then
		die "set PROFILE (or AWS_PROFILE) to an AWS profile, in the environment or the settings file"
	fi
fi

cache=${XDG_CACHE_HOME:-$HOME/.cache}/bedrock-fleet-web/envs
mkdir -p "$cache"

# verify waits for <url>/healthz to answer with version <want>, then for /readyz (the first
# reports loaded). CURL_ARGS can route the name to the load balancer before DNS has it.
CURL_ARGS=()
verify() {
	local url=$1 want=$2 body='' got
	if dry; then
		say "check $url/healthz and /readyz, and that it runs $want"
		return
	fi
	for _ in $(seq 1 60); do
		body=$(curl -fsS --max-time 10 "${CURL_ARGS[@]}" "$url/healthz" 2>/dev/null) && break
		sleep "$POLL"
	done
	[[ -n $body ]] || die "$url/healthz didn't answer 200 within 5 minutes"
	got=$(sed -nE 's/.*"version":"([^"]*)".*/\1/p' <<<"$body")
	[[ ${got#v} == "${want#v}" ]] || die "$url runs version '${got}', not $want: the new version didn't start"
	grep -q '"status":"ok"' <<<"$body" || say "warning: $url/healthz says $body"
	for _ in $(seq 1 60); do
		curl -fsS --max-time 10 "${CURL_ARGS[@]}" "$url/readyz" >/dev/null 2>&1 && {
			say "healthy: $url runs $got and serves the reports"
			return
		}
		sleep "$POLL"
	done
	die "$url/readyz didn't answer 200 within 5 minutes: the reports didn't load (see the app's log)"
}

# ---------------------------------------------------------------------------------------- dev

ctx=kind-$CLUSTER
cluster_exists() { kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; }
release_exists() { helm status fleet --kube-context "$ctx" -n fleet >/dev/null 2>&1; }
running_image() {
	kubectl --context "$ctx" -n fleet get deployment fleet-bedrock-fleet-web \
		-o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null || true
}

# dev_aws finds the bucket, its region and the global admin from the profile; read-only calls.
dev_aws() {
	local caller account
	caller=$(aws sts get-caller-identity --query Arn --output text)
	account=$(cut -d: -f5 <<<"$caller")
	BUCKET=${BUCKET:-bedrock-reports-$account}
	if [[ -z ${GLOBAL_ROLES:-} ]]; then
		GLOBAL_ROLES=$caller
		[[ $caller == *:assumed-role/* ]] && GLOBAL_ROLES="arn:aws:iam::$account:role/$(cut -d/ -f2 <<<"$caller")"
	fi
	REGION=$(aws s3api get-bucket-location --bucket "$BUCKET" --query LocationConstraint --output text)
	[[ $REGION == None || $REGION == null ]] && REGION=us-east-1
}

dev_setup() {
	need kind kubectl docker aws
	if ! cluster_exists; then
		say "kind cluster $CLUSTER, the app on 127.0.0.1:$PORT"
		run kind create cluster --name "$CLUSTER" --wait 2m --config /dev/stdin <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: 30080, hostPort: $PORT, listenAddress: 127.0.0.1}
EOF
	fi
	# The profile's short-lived credentials, for reading the bucket; setup (or up) renews them.
	say "AWS credentials of $PROFILE in the cluster (to read the bucket; env-up renews them)"
	local creds
	creds=$(aws configure export-credentials --format env-no-export)
	if ! dry; then
		kubectl --context "$ctx" create namespace fleet --dry-run=client -o yaml | kubectl --context "$ctx" apply -f - >/dev/null
		kubectl --context "$ctx" -n fleet create secret generic fleet-aws --from-env-file=/dev/stdin \
			--dry-run=client -o yaml <<<"$creds" | kubectl --context "$ctx" apply -f - >/dev/null
	fi
}

# dev_image builds (or pulls) the image bedrock-fleet-web:<VERSION> and loads it into the cluster.
# want is the version it reports.
dev_image() {
	VERSION=${VERSION:-dev}
	[[ $VERSION =~ ^[A-Za-z0-9_.-]+$ ]] || die "VERSION must be an image tag, not $VERSION"
	if [[ ${PULL:-} == 1 ]]; then
		[[ $VERSION != dev ]] || die "PULL=1 needs VERSION=<a release tag>"
		say "image $REPO:$VERSION"
		run docker pull -q "$REPO:$VERSION" >/dev/null
		run docker tag "$REPO:$VERSION" "bedrock-fleet-web:$VERSION"
		want=$VERSION
	else
		want=$VERSION
		[[ $VERSION == dev ]] && want=$(git describe --tags --always --dirty)
		say "image bedrock-fleet-web:$VERSION from this checkout (reports $want)"
		run docker build -q -f deploy/docker/Dockerfile --build-arg "VERSION=$want" \
			--build-arg "BUILDPLATFORM=$(docker version -f '{{.Server.Os}}/{{.Server.Arch}}')" \
			-t "bedrock-fleet-web:$VERSION" . >/dev/null
	fi
	run kind load docker-image "bedrock-fleet-web:$VERSION" --name "$CLUSTER"
}

# dev_deploy installs (install) or upgrades (upgrade) the release to VERSION and checks it runs.
dev_deploy() {
	local mode=$1 old values want
	need kind kubectl helm docker aws curl
	cluster_exists || die "no kind cluster $CLUSTER: run env-setup ENV=dev first"
	if [[ $mode == install ]] && release_exists; then
		die "the release fleet is installed ($(running_image)): use env-upgrade ENV=dev"
	fi
	[[ $mode == upgrade ]] && ! release_exists && die "the release fleet isn't installed: use env-install ENV=dev"
	dev_aws
	old=$(running_image)
	dev_image
	say "version: ${old:-none} -> bedrock-fleet-web:$VERSION"

	values=$(mktemp)
	trap 'rm -f "$values"; trap - RETURN' RETURN
	cat >"$values" <<EOF
replicaCount: 1
image: {repository: bedrock-fleet-web, tag: "$VERSION", pullPolicy: Never}
devPostgres: {enabled: true}
service: {type: NodePort, nodePort: 30080}
config:
  baseURL: http://localhost:$PORT
  bucket: "$BUCKET"
  region: "$REGION"
  discoverQueue: false
  globalRoles: [$(sed -E 's/([^,]+)/"\1"/g' <<<"$GLOBAL_ROLES")]
extraEnv:
  - {name: AWS_REGION, value: "$REGION"}
EOF
	local k
	for k in AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN; do
		echo "  - {name: $k, valueFrom: {secretKeyRef: {name: fleet-aws, key: $k, optional: true}}}" >>"$values"
	done

	say "helm $mode of the release fleet in namespace fleet"
	run helm "$mode" fleet deploy/helm/bedrock-fleet-web --kube-context "$ctx" -n fleet -f "$values" --wait --timeout 5m
	# The same tag (dev) or renewed credentials: restart the app's pod to pick them up.
	[[ $old == "bedrock-fleet-web:$VERSION" ]] &&
		run kubectl --context "$ctx" -n fleet rollout restart deployment/fleet-bedrock-fleet-web
	run kubectl --context "$ctx" -n fleet rollout status deployment/fleet-bedrock-fleet-web --timeout 5m
	verify "http://localhost:$PORT" "$want"
	[[ -n $old && $old != "bedrock-fleet-web:$VERSION" ]] &&
		say "previous version ${old#*:}; roll back with: make env-upgrade ENV=dev VERSION=${old#*:}"
	cat >&2 <<MSG
bedrock-fleet-web (dev) on http://localhost:$PORT: bucket $BUCKET ($REGION), read-only, pull mode
global admin: $GLOBAL_ROLES
sign in:      bedrock-fleet web login http://localhost:$PORT --profile $PROFILE
tear down:    make env-down ENV=dev
MSG
}

dev_status() {
	need kind
	cluster_exists || { say "no kind cluster $CLUSTER (env-setup ENV=dev)"; return; }
	say "kind cluster $CLUSTER"
	release_exists || { say "the release fleet isn't installed (env-install ENV=dev)"; return; }
	helm status fleet --kube-context "$ctx" -n fleet | sed -n '1,6p' >&2
	say "image $(running_image)"
	local body
	body=$(curl -fsS --max-time 5 "http://localhost:$PORT/healthz" 2>/dev/null) || body="no answer"
	say "health http://localhost:$PORT/healthz: $body"
}

dev_uninstall() {
	need kind helm
	if cluster_exists && release_exists; then
		run helm uninstall fleet --kube-context "$ctx" -n fleet --wait
	else
		say "the release fleet isn't installed"
	fi
}

dev_teardown() {
	need kind
	if cluster_exists; then
		run kind delete cluster --name "$CLUSTER"
	else
		say "no kind cluster $CLUSTER"
	fi
	local image
	for image in $(docker images bedrock-fleet-web --format '{{.Repository}}:{{.Tag}}' 2>/dev/null); do
		run docker image rm "$image" >/dev/null
	done
}

# --------------------------------------------------------------------------------- staging, prod

check_settings() {
	local k
	for k in ACCOUNT REGION STACK BUCKET GLOBAL_ROLES VPC_ID PUBLIC_SUBNET_IDS DATABASE_SUBNET_IDS; do
		[[ -n ${!k:-} ]] || die "$k is empty in the settings"
	done
	for k in ACCOUNT BUCKET GLOBAL_ROLES VPC_ID PUBLIC_SUBNET_IDS DATABASE_SUBNET_IDS; do
		[[ ${!k} =~ 111122223333|vpc-0abc|subnet-0[a-d](,|$) ]] &&
			die "$k still has the example value ${!k}: copy deploy/envs/$env.env, fill it in and pass it as ENV_FILE"
	done
	[[ $STACK == bedrock-fleet-web-* ]] || die "STACK must start with bedrock-fleet-web-, not $STACK"
	local account
	account=$(aws sts get-caller-identity --query Account --output text)
	if [[ $account != "$ACCOUNT" ]]; then
		local who="the AWS credentials are"
		[[ -n $PROFILE ]] && who="profile $PROFILE is"
		die "$who in account $account, the settings say $ACCOUNT"
	fi
	export AWS_REGION=$REGION
}

# keeps says whether the environment keeps its data when it goes (RETAIN_ON_DELETE=true).
keeps() { [[ ${RETAIN_ON_DELETE:-false} == true ]]; }

# snapshot_prefix starts the names of the stack's snapshots: the final ones CloudFormation takes
# and the pre-upgrade ones this script takes. Rotation and purge touch no other snapshot.
snapshot_prefix() { echo "${STACK,,}-snapshot-"; }

stack_status() {
	aws cloudformation describe-stacks --stack-name "$STACK" --query 'Stacks[0].StackStatus' \
		--output text 2>/dev/null || echo NONE
}
stack_parameter() {
	local v
	v=$(aws cloudformation describe-stacks --stack-name "$STACK" \
		--query "Stacks[0].Parameters[?ParameterKey=='$1'].ParameterValue" --output text 2>/dev/null || true)
	[[ $v == None ]] || echo "$v"
}
stack_tag() {
	local v
	v=$(aws cloudformation describe-stacks --stack-name "$STACK" \
		--query "Stacks[0].Tags[?Key=='$1'].Value" --output text 2>/dev/null || true)
	[[ $v == None ]] || echo "$v"
}
stack_output() {
	local v
	v=$(aws cloudformation describe-stacks --stack-name "$STACK" \
		--query "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue" --output text 2>/dev/null || true)
	[[ $v == None ]] || echo "$v"
}
stack_resource() {
	aws cloudformation describe-stack-resources --stack-name "$STACK" \
		--query "StackResources[?ResourceType=='$1'].PhysicalResourceId" --output text
}

# endpoint sets URL to the app's address, and CURL_ARGS to reach a DomainName through the load
# balancer, so the checks work before DNS has it. Without a domain, a localhost BaseUrl (used with a
# local forward for web login over HTTP) or an empty BaseUrl checks the load balancer on port 80.
endpoint() {
	CURL_ARGS=() URL=${BASE_URL:-}
	local lb
	if [[ -n ${DOMAIN_NAME:-} ]]; then
		[[ -n $URL ]] && return
		URL=https://$DOMAIN_NAME
		lb=$(stack_output LoadBalancerDnsName)
		[[ -n $lb ]] && CURL_ARGS=(--connect-to "$DOMAIN_NAME:443:$lb:443")
		return 0
	fi
	if [[ -z $URL || $URL =~ ^http://(localhost|127\.0\.0\.1)(:|/|$) ]]; then
		lb=$(stack_output LoadBalancerDnsName)
		[[ -n $lb ]] && URL=http://$lb
	fi
	return 0
}

# image_digest prints the digest a registry has for an image reference.
image_digest() {
	if command -v crane >/dev/null; then
		crane digest "$1" 2>/dev/null
	elif docker buildx version >/dev/null 2>&1; then
		docker buildx imagetools inspect "$1" 2>/dev/null | awk '/^Digest:/ {print $2; exit}'
	else
		die "install crane, or docker with buildx, to look up $1"
	fi
}

# resolve_image pins VERSION to a digest: IMAGE is <repo>:<tag>@<digest>, TAG the version it reports.
resolve_image() {
	[[ -n ${VERSION:-} ]] || die "set VERSION=<release tag>, in the environment or the settings ($settings)"
	TAG=${VERSION%%@*}
	[[ $TAG != latest ]] || die "VERSION=latest isn't a version: pick a release tag"
	local digest pinned=
	[[ $VERSION == *@sha256:* ]] && pinned=${VERSION#*@}
	digest=$(image_digest "$REPO:$TAG") || true
	[[ $digest == sha256:* ]] || die "can't find the image $REPO:$TAG (is the tag released, and can this machine pull it?)"
	[[ -z $pinned || $pinned == "$digest" ]] || die "$REPO:$TAG is $digest now, not the pinned $pinned"
	IMAGE=$REPO:$TAG@$digest
}

stack_setup() {
	need aws
	check_settings
	say "check $ACCOUNT/$REGION for $STACK"
	if ! aws iam get-role --role-name AWSServiceRoleForECS >/dev/null 2>&1; then
		say "the account's ECS service-linked role"
		run aws iam create-service-linked-role --aws-service-name ecs.amazonaws.com >/dev/null
	fi
	local region who=${PROFILE:-the AWS credentials}
	region=$(aws s3api get-bucket-location --bucket "$BUCKET" --query LocationConstraint --output text 2>/dev/null) ||
		die "can't see the bucket $BUCKET with $who"
	[[ $region == None || $region == null ]] && region=us-east-1
	[[ $region == "$REGION" ]] || die "the bucket $BUCKET is in $region, the settings say REGION=$REGION"
	local vpcs
	# shellcheck disable=SC2046 # subnet IDs, split on purpose
	vpcs=$(aws ec2 describe-subnets --subnet-ids $(tr , ' ' <<<"$PUBLIC_SUBNET_IDS,$DATABASE_SUBNET_IDS") \
		--query 'Subnets[].VpcId' --output text 2>/dev/null) || die "can't find the subnets $PUBLIC_SUBNET_IDS,$DATABASE_SUBNET_IDS"
	tr '\t' '\n' <<<"$vpcs" | grep -qvx "$VPC_ID" && die "the subnets aren't all in $VPC_ID: $vpcs"
	if [[ -n ${CERTIFICATE_ARN:-} ]]; then
		local cert
		cert=$(aws acm describe-certificate --certificate-arn "$CERTIFICATE_ARN" --query Certificate.Status --output text 2>/dev/null) ||
			die "can't find the certificate $CERTIFICATE_ARN in $REGION"
		[[ $cert == ISSUED ]] || die "the certificate $CERTIFICATE_ARN is $cert, not ISSUED"
	fi
	if [[ -n ${HOSTED_ZONE_ID:-} ]]; then
		aws route53 get-hosted-zone --id "$HOSTED_ZONE_ID" >/dev/null 2>&1 || die "can't find the hosted zone $HOSTED_ZONE_ID"
	fi
	local eip
	for eip in ${IP_ALLOCATION_ID:-} ${SECOND_IP_ALLOCATION_ID:-}; do
		aws ec2 describe-addresses --allocation-ids "$eip" >/dev/null 2>&1 ||
			die "can't find the Elastic IP allocation $eip in $REGION"
	done
	resolve_image
	say "ready: bucket $BUCKET ($REGION), VPC $VPC_ID, image $IMAGE"
}

# pick_snapshot prints the snapshot the stack's database comes from. An existing stack keeps the
# one it was made with: a different one would replace the database. A new one takes RESTORE, or
# the newest snapshot of an earlier stack of the same name when the environment keeps data.
pick_snapshot() {
	local status=$1 current
	if [[ $status != NONE && $status != REVIEW_IN_PROGRESS ]]; then
		current=$(stack_parameter DatabaseSnapshot)
		local want=${RESTORE:-$current}
		[[ $want == none ]] && want=
		[[ $want == "$current" ]] ||
			die "$STACK exists with DatabaseSnapshot='$current'; RESTORE=${RESTORE} would replace its database. Run env-teardown first."
		[[ -n $current ]] && say "keep the database restored from $current"
		echo "$current"
		return
	fi
	local snap=${RESTORE:-}
	if [[ $snap == none ]]; then
		say "start with an empty database (RESTORE=none)"
		return
	fi
	if [[ -z $snap ]]; then
		keeps || { say "start with an empty database"; return; }
		snap=$(newest_snapshot available | cut -f1)
		if [[ -z $snap ]]; then
			say "start with an empty database (no kept snapshot of $STACK)"
			return
		fi
	fi
	local info key created
	info=$(aws rds describe-db-snapshots --db-snapshot-identifier "$snap" \
		--query 'DBSnapshots[0].[Status,SnapshotCreateTime,KmsKeyId]' --output text 2>/dev/null) ||
		die "no snapshot $snap in $ACCOUNT/$REGION"
	read -r status created key <<<"$info"
	[[ $status == available ]] || die "snapshot $snap is $status, not available"
	if [[ -n $key && $key != None ]]; then
		local state
		state=$(aws kms describe-key --key-id "$key" --query KeyMetadata.KeyState --output text 2>/dev/null) ||
			die "can't read the snapshot's KMS key $key: a restore needs it"
		[[ $state == Enabled ]] || die "the snapshot's KMS key $key is $state: a restore needs it enabled"
	fi
	say "restore the database from $snap (taken $created); RESTORE=none starts empty instead"
	echo "$snap"
}

# newest_snapshot prints the id and time of the stack's newest snapshot ([available] ones only).
newest_snapshot() {
	local filter
	filter="starts_with(DBSnapshotIdentifier, '$(snapshot_prefix)')"
	[[ ${1:-} == available ]] && filter="$filter && Status=='available'"
	aws rds describe-db-snapshots --snapshot-type manual \
		--query "sort_by(DBSnapshots[?$filter], &SnapshotCreateTime)[-1].[DBSnapshotIdentifier,SnapshotCreateTime]" \
		--output text | grep -v '^None' || true
}

# rotate keeps only the snapshot <new> of the stack, once it's available.
rotate() {
	local new=$1 x status
	if ! dry; then
		status=$(aws rds describe-db-snapshots --db-snapshot-identifier "$new" --query 'DBSnapshots[0].Status' --output text)
		[[ $status == available ]] || die "the snapshot $new is $status: the older snapshots stay"
	fi
	for x in $(kept_snapshots); do
		[[ $x == "$new" ]] && continue
		status=$(aws rds describe-db-snapshots --db-snapshot-identifier "$x" --query 'DBSnapshots[0].Status' --output text)
		if [[ $status != available ]]; then
			say "keep the snapshot $x for now: it's $status"
			continue
		fi
		say "delete the older snapshot $x (the newest is $new)"
		run aws rds delete-db-snapshot --db-snapshot-identifier "$x" >/dev/null
	done
}

# promoted checks that prod gets an image staging runs healthy, or the one prod ran before.
promoted() {
	local digest=${IMAGE#*@}
	if [[ ${FORCE:-} == 1 ]]; then
		say "FORCE=1: no check that staging runs $digest"
		return
	fi
	if [[ ${PREVIOUS_IMAGE:-} == *"@$digest" ]]; then
		say "$digest is the image prod ran before: a rollback"
		return
	fi
	[[ -n ${STAGING_ENV_FILE:-} ]] ||
		die "prod takes only an image staging runs healthy: set STAGING_ENV_FILE=<staging's settings>, or FORCE=1"
	local staging
	staging=$(staging_image "$STAGING_ENV_FILE") || die "staging isn't healthy, so it can't vouch for $digest (FORCE=1 skips the check)"
	[[ $staging == *"@$digest" ]] || die "staging runs $staging, not $digest: upgrade staging first (FORCE=1 skips the check)"
	say "staging runs $digest healthy"
}

# staging_image prints the image the staging stack runs, if its stack and app are healthy.
staging_image() (
	unset PROFILE AWS_PROFILE ACCOUNT REGION STACK BASE_URL DOMAIN_NAME AWS_REGION
	load "$1"
	PROFILE=${STAGING_PROFILE:-${PROFILE:-}}
	[[ -n $PROFILE ]] || die "set PROFILE in $1, or STAGING_PROFILE"
	export AWS_PROFILE=$PROFILE AWS_REGION=$REGION
	local account status image body
	account=$(aws sts get-caller-identity --query Account --output text)
	[[ $account == "$ACCOUNT" ]] || die "staging: profile $PROFILE is in account $account, its settings say $ACCOUNT"
	status=$(stack_status)
	[[ $status == CREATE_COMPLETE || $status == UPDATE_COMPLETE ]] || die "staging's stack $STACK is $status"
	image=$(stack_parameter Image)
	endpoint
	[[ -n $URL ]] || die "staging has no DOMAIN_NAME or BASE_URL to check"
	body=$(curl -fsS --max-time 10 "${CURL_ARGS[@]}" "$URL/healthz" 2>/dev/null) || die "staging: $URL/healthz doesn't answer"
	grep -q '"status":"ok"' <<<"$body" || die "staging: $URL/healthz says $body"
	echo "$image"
)

# parameters writes the template parameters as JSON, for create-change-set.
# On UPDATE of an existing stack that owns its own Elastic IP (IpAllocationId was empty when
# created), skip passing IP_ALLOCATION_ID so CloudFormation doesn't remove the stack's Ip resource
# (which would trip the stateful EIP guard); the pinned ID is used on a fresh install/reinstall.
parameters() {
	local snapshot=$1 type=${2:-CREATE} kv first=1
	local params=(
		"Image=$IMAGE" "Bucket=$BUCKET" "GlobalRoles=$GLOBAL_ROLES" "VpcId=$VPC_ID"
		"PublicSubnetIds=$PUBLIC_SUBNET_IDS" "DatabaseSubnetIds=$DATABASE_SUBNET_IDS"
		"RetainOnDelete=${RETAIN_ON_DELETE:-false}" "AllowedCidr=${ALLOWED_CIDR:-0.0.0.0/0}"
		"DatabaseSnapshot=$snapshot"
	)
	if [[ -n ${IP_ALLOCATION_ID:-} ]]; then
		if [[ $type == UPDATE && -z $(stack_parameter IpAllocationId) ]]; then
			say "keeping the stack's own Elastic IP (IP_ALLOCATION_ID=$IP_ALLOCATION_ID is pinned for reinstall)"
		else
			params+=("IpAllocationId=$IP_ALLOCATION_ID")
		fi
	fi
	if [[ -n ${SECOND_IP_ALLOCATION_ID:-} ]]; then
		if [[ $type == UPDATE && -z $(stack_parameter SecondIpAllocationId) ]]; then
			say "keeping the stack's own second Elastic IP (SECOND_IP_ALLOCATION_ID=$SECOND_IP_ALLOCATION_ID is pinned for reinstall)"
		else
			params+=("SecondIpAllocationId=$SECOND_IP_ALLOCATION_ID")
		fi
	fi
	[[ -n ${DOMAIN_NAME:-} ]] && params+=("DomainName=$DOMAIN_NAME")
	[[ -n ${CERTIFICATE_ARN:-} ]] && params+=("CertificateArn=$CERTIFICATE_ARN")
	[[ -n ${HOSTED_ZONE_ID:-} ]] && params+=("HostedZoneId=$HOSTED_ZONE_ID")
	[[ -n ${BASE_URL:-} ]] && params+=("BaseUrl=$BASE_URL")
	# shellcheck disable=SC2206 # Key=Value words, split on purpose
	[[ -n ${EXTRA_PARAMETERS:-} ]] && params+=($EXTRA_PARAMETERS)
	printf '['
	for kv in "${params[@]}"; do
		local k=${kv%%=*} v=${kv#*=}
		v=${v//\\/\\\\} v=${v//\"/\\\"}
		((first)) || printf ','
		first=0
		printf '\n  {"ParameterKey": "%s", "ParameterValue": "%s"}' "$k" "$v"
	done
	printf '\n]\n'
}

# stateful are the resources a change set may not replace or remove: they hold data or addresses.
stateful='AWS::RDS::DBInstance|AWS::SecretsManager::Secret|AWS::EC2::EIP|AWS::Logs::LogGroup'

# stack_deploy creates (install) or updates (upgrade) the stack at VERSION through a change set:
# it shows the changes, refuses one that replaces data, snapshots prod's database, runs it and
# checks the app runs the new version.
stack_deploy() {
	local mode=$1 status old snapshot type=UPDATE name changes
	need aws curl
	check_settings
	status=$(stack_status)
	if [[ $mode == install ]]; then
		[[ $status == NONE || $status == REVIEW_IN_PROGRESS ]] ||
			die "$STACK exists ($status): use env-upgrade, or env-teardown first"
		type=CREATE
	else
		[[ $status =~ ^(CREATE|UPDATE|UPDATE_ROLLBACK)_COMPLETE$ ]] ||
			die "$STACK is $status: env-upgrade needs a stack that finished its last change (env-install if there's none)"
	fi
	resolve_image
	old=$(stack_tag bedrock-fleet:version) PREVIOUS_IMAGE=$(stack_tag bedrock-fleet:previous-image)
	local old_image
	old_image=$(stack_parameter Image)
	# A rerun of the same image (a settings change) keeps the rollback target.
	local previous=${old_image:-none}
	[[ -n $old_image && $old_image == "$IMAGE" && -n $PREVIOUS_IMAGE ]] && previous=$PREVIOUS_IMAGE
	if [[ -z $old && -n $old_image ]]; then
		old=${old_image%@*}
		old=${old##*:}
	fi
	say "version: ${old:-none} -> $TAG ($IMAGE)"
	[[ $env == prod ]] && promoted
	snapshot=$(pick_snapshot "$status")

	local work
	work=$(mktemp -d)
	trap 'rm -rf "$work"; trap - RETURN' RETURN
	parameters "$snapshot" "$type" >"$work/parameters.json"
	name=fleet-env-$(date -u +%Y%m%d%H%M%S)
	say "change set $name ($type)"
	dry && sed 's/^/    /' "$work/parameters.json" >&2
	run aws cloudformation create-change-set --stack-name "$STACK" --change-set-name "$name" \
		--change-set-type "$type" --template-body file://deploy/aws/bedrock-fleet-web-ecs.yaml \
		--capabilities CAPABILITY_IAM CAPABILITY_AUTO_EXPAND --parameters "file://$work/parameters.json" \
		--tags "Key=bedrock-fleet:env,Value=$env" "Key=bedrock-fleet:version,Value=$TAG" \
		"Key=bedrock-fleet:previous-image,Value=$previous" >/dev/null
	if ! dry; then
		if ! aws cloudformation wait change-set-create-complete --stack-name "$STACK" --change-set-name "$name" 2>/dev/null; then
			local reason
			reason=$(aws cloudformation describe-change-set --stack-name "$STACK" --change-set-name "$name" \
				--query StatusReason --output text)
			aws cloudformation delete-change-set --stack-name "$STACK" --change-set-name "$name"
			if [[ $reason == *"didn't contain changes"* || $reason == *"No updates"* ]]; then
				say "no changes: $STACK runs $TAG already"
				verify_stack
				return
			fi
			die "the change set failed: $reason"
		fi
		changes=$(aws cloudformation describe-change-set --stack-name "$STACK" --change-set-name "$name" \
			--query 'Changes[].ResourceChange.[Action,ResourceType,LogicalResourceId,Replacement]' --output text)
		awk '{printf "  %-7s %-40s %-28s replace=%s\n", $1, $2, $3, $4}' <<<"$changes" >&2
		local risky
		risky=$(awk -v re="^($stateful)$" '$2 ~ re && ($1 == "Remove" || $4 == "True" || $4 == "Conditional")' <<<"$changes")
		if [[ -n $risky ]]; then
			discard "$name" "$type"
			die "the change would replace or remove data:
$risky
Nothing changed. Check the settings (DatabaseSnapshot, subnets, the database's settings in EXTRA_PARAMETERS)."
		fi
	fi
	confirm "$mode" || {
		dry || discard "$name" "$type"
		die "set CONFIRM=$STACK to $mode it"
	}
	[[ $mode == upgrade && $env == prod ]] && keeps && preupgrade_snapshot

	say "run the change set"
	run aws cloudformation execute-change-set --stack-name "$STACK" --change-set-name "$name"
	if ! dry; then
		local wait=stack-update-complete
		[[ $type == CREATE ]] && wait=stack-create-complete
		if ! aws cloudformation wait "$wait" --stack-name "$STACK"; then
			# shellcheck disable=SC2016 # a JMESPath literal
			aws cloudformation describe-stack-events --stack-name "$STACK" --max-items 40 \
				--query 'StackEvents[?ends_with(ResourceStatus, `FAILED`)].[LogicalResourceId,ResourceStatusReason]' \
				--output text >&2 || true
			die "$STACK didn't $mode (it's $(stack_status)); the events above say why"
		fi
	fi
	verify_stack
	record "${old:-none}"
}

discard() {
	aws cloudformation delete-change-set --stack-name "$STACK" --change-set-name "$1" || true
	# A refused first change set leaves an empty stack in REVIEW_IN_PROGRESS.
	[[ $2 == CREATE ]] && aws cloudformation delete-stack --stack-name "$STACK"
	return 0
}

preupgrade_snapshot() {
	if [[ ${SNAPSHOT:-1} == 0 ]]; then
		say "SNAPSHOT=0: no snapshot of the database before the upgrade"
		return
	fi
	local db id
	db=$(stack_resource AWS::RDS::DBInstance)
	id=$(snapshot_prefix)preupgrade-$(date -u +%Y%m%d-%H%M%S)
	say "wait for the database $db to be available (e.g. automated backup or maintenance)"
	dry || aws rds wait db-instance-available --db-instance-identifier "$db" ||
		die "the database $db didn't become available; nothing was upgraded"
	say "snapshot the database $db before the upgrade: $id (SNAPSHOT=0 skips it)"
	run aws rds create-db-snapshot --db-instance-identifier "$db" --db-snapshot-identifier "$id" \
		--tags "Key=bedrock-fleet:stack,Value=$STACK" >/dev/null
	dry || aws rds wait db-snapshot-available --db-snapshot-identifier "$id" ||
		die "the snapshot $id didn't become available; nothing was upgraded"
	rotate "$id"
}

# verify_stack waits for the service's deployment, then checks the app runs TAG.
verify_stack() {
	if ! dry; then
		local cluster service state=
		cluster=$(stack_resource AWS::ECS::Cluster) service=$(stack_resource AWS::ECS::Service)
		for _ in $(seq 1 60); do
			# shellcheck disable=SC2016 # a JMESPath literal
			state=$(aws ecs describe-services --cluster "$cluster" --services "$service" \
				--query 'services[0].deployments[?status==`PRIMARY`]|[0].rolloutState' --output text)
			[[ $state == COMPLETED || $state == FAILED ]] && break
			sleep "$POLL"
		done
		[[ $state == FAILED ]] && die "the ECS deployment FAILED: the circuit breaker rolled it back to the previous version"
		[[ $state == COMPLETED ]] || die "the ECS deployment is still $state after 5 minutes"
	fi
	endpoint
	if [[ -z $URL ]]; then
		say "warning: no DOMAIN_NAME or BASE_URL, so no health check"
		return
	fi
	verify "$URL" "$TAG"
}

# record keeps the version: a line in the history, and VERSION in the settings file if it's yours.
record() {
	local old=$1
	dry && return
	printf '%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$TAG" "$IMAGE" >>"$cache/$ACCOUNT-$REGION-$STACK.versions"
	if [[ -n ${ENV_FILE:-} && $ENV_FILE != deploy/envs/* ]] && grep -q '^VERSION=' "$ENV_FILE"; then
		local tmp
		tmp=$(mktemp)
		sed -E "s|^VERSION=[^[:space:]#]*|VERSION=$TAG|" "$ENV_FILE" >"$tmp" && cat "$tmp" >"$ENV_FILE"
		rm -f "$tmp"
	fi
	[[ $old != none && $old != "$TAG" ]] &&
		say "previous version $old; roll back with: make env-upgrade ENV=$env VERSION=$old"
	say "$STACK runs $TAG"
}

stack_status_report() {
	need aws
	check_settings
	local status
	status=$(stack_status)
	say "$STACK in $ACCOUNT/$REGION: $status"
	if [[ $status != NONE ]]; then
		echo "  version   $(stack_tag bedrock-fleet:version)" >&2
		echo "  image     $(stack_parameter Image)" >&2
		echo "  previous  $(stack_tag bedrock-fleet:previous-image)" >&2
		echo "  restored  $(stack_parameter DatabaseSnapshot)" >&2
		endpoint
		if [[ -n $URL ]]; then
			echo "  health    $(curl -fsS --max-time 10 "${CURL_ARGS[@]}" "$URL/healthz" 2>/dev/null || echo "no answer from $URL")" >&2
		fi
	fi
	local x
	for x in $(kept_snapshots); do echo "  snapshot  $x" >&2; done
	[[ -f $cache/$ACCOUNT-$REGION-$STACK.versions ]] && tail -3 "$cache/$ACCOUNT-$REGION-$STACK.versions" | sed 's/^/  deployed  /' >&2
	return 0
}

# confirm asks for the stack's name before prod changes and before a purge.
confirm() {
	local what=$1
	[[ $env == prod || ${PURGE:-} == 1 ]] || return 0
	[[ $what == teardown || $env == prod ]] || return 0
	if dry && [[ -z ${CONFIRM:-} ]]; then
		say "DRY_RUN: $what would ask for the stack name, $STACK"
		return 0
	fi
	if [[ -z ${CONFIRM:-} && -t 0 ]]; then
		read -r -p "Type the stack name, $STACK, to $what it: " CONFIRM
	fi
	[[ ${CONFIRM:-} == "$STACK" ]]
}

# stack_teardown deletes the stack, then whatever it leaves behind. The leftovers are found from the
# stack's own resources, saved first, so a second run finishes a cleanup that failed half-way.
stack_teardown() {
	need aws
	check_settings
	local state=$cache/$ACCOUNT-$REGION-$STACK.leftovers status started
	status=$(stack_status)
	if [[ $status != NONE ]]; then
		local resources
		resources=$(aws cloudformation describe-stack-resources --stack-name "$STACK" \
			--query 'StackResources[].[ResourceType,PhysicalResourceId]' --output text)
		grep -q '^AWS::S3::Bucket' <<<"$resources" && die "$STACK has a bucket; this script never deletes one"
		grep -E '^AWS::(RDS::DBInstance|EC2::EIP|SecretsManager::Secret|Lambda::Function|EC2::SecurityGroup|Logs::LogGroup)[[:space:]]' \
			<<<"$resources" >"$state" || true
	else
		say "no stack $STACK"
	fi
	plan "$state"
	confirm teardown || die "set CONFIRM=$STACK to tear it down"

	started=$(date -u +%Y-%m-%dT%H:%M:%S)
	if [[ $status != NONE ]]; then
		local db
		db=$(awk '$1=="AWS::RDS::DBInstance"{print $2}' "$state")
		if [[ -n $db ]] && aws rds describe-db-instances --db-instance-identifier "$db" \
			--query 'DBInstances[0].DeletionProtection' --output text 2>/dev/null | grep -q True; then
			say "turn off the database's deletion protection"
			run aws rds modify-db-instance --db-instance-identifier "$db" --no-deletion-protection --apply-immediately >/dev/null
		fi

		say "delete stack $STACK"
		run aws cloudformation delete-stack --stack-name "$STACK"
		if ! dry && ! aws cloudformation wait stack-delete-complete --stack-name "$STACK"; then
			# Usually a network interface still in a security group: free them and try once more.
			delete_free_enis "$state"
			run aws cloudformation delete-stack --stack-name "$STACK"
			aws cloudformation wait stack-delete-complete --stack-name "$STACK" ||
				die "$STACK didn't delete; see its events, then run env-teardown again"
		fi
	fi
	[[ -f $state ]] && cleanup "$state"
	if [[ ${PURGE:-} == 1 ]]; then
		purge
	elif keeps && [[ $status != NONE ]]; then
		local newest
		newest=$(newest_snapshot)
		if [[ -n $newest && $(cut -f2 <<<"$newest") > "$started" ]]; then
			newest=$(cut -f1 <<<"$newest")
			say "wait for the final snapshot $newest"
			dry || aws rds wait db-snapshot-available --db-snapshot-identifier "$newest" ||
				die "the final snapshot $newest didn't become available; the older ones stay"
			rotate "$newest"
		elif ! dry; then
			say "warning: no final snapshot of the database turned up; the older ones stay"
		fi
		say "kept: the final database snapshot and the app's log group; env-install restores it, PURGE=1 deletes them"
	fi
	say "$STACK is gone; the report bucket $BUCKET is untouched"
}

# plan lists what teardown deletes and what it keeps, before it asks to go on.
plan() {
	local state=$1
	say "env-teardown $env: $STACK in $ACCOUNT/$REGION"
	if [[ -f $state ]]; then
		awk '{printf "  delete  %-28s %s\n", $1, $2}' "$state" >&2
		if keeps && [[ ${PURGE:-} != 1 ]]; then
			echo "  keep    a final snapshot of the database (the older ones go once it's available), and the app's log group" >&2
		fi
	fi
	if [[ ${PURGE:-} == 1 ]]; then
		local x
		for x in $(kept_snapshots) $(kept_backups) $(kept_log_groups); do
			echo "  purge   $x" >&2
		done
		echo "  purge   the final snapshot the stack takes now, if it does" >&2
	elif keeps; then
		local x
		for x in $(kept_snapshots); do echo "  replace $x" >&2; done
	fi
	echo "  never   the report bucket $BUCKET" >&2
}

# kept_snapshots, kept_backups and kept_log_groups find what earlier stacks of this name kept.
kept_snapshots() {
	aws rds describe-db-snapshots --snapshot-type manual \
		--query "DBSnapshots[?starts_with(DBSnapshotIdentifier, '$(snapshot_prefix)')].DBSnapshotIdentifier" --output text |
		tr '\t' '\n' | grep -v '^None$' || true
}

kept_backups() {
	aws rds describe-db-instance-automated-backups \
		--query "DBInstanceAutomatedBackups[?starts_with(DBInstanceIdentifier, '${STACK,,}-database-')].DbiResourceId" --output text |
		tr '\t' '\n' | grep -v '^None$' || true
}

# CloudFormation names them <stack>-<LogicalId>-<suffix>; the capital keeps out <stack>-2-...
kept_log_groups() {
	local prefix
	for prefix in "$STACK-" "/aws/lambda/$STACK-"; do
		aws logs describe-log-groups --log-group-name-prefix "$prefix" --query 'logGroups[].logGroupName' --output text |
			tr '\t' '\n' | grep -E "^${prefix}[A-Z]" || true
	done
}

purge() {
	local x status
	for x in $(kept_snapshots); do
		status=$(aws rds describe-db-snapshots --db-snapshot-identifier "$x" --query 'DBSnapshots[0].Status' --output text)
		[[ $status == available || ${DRY_RUN:-} == 1 ]] || aws rds wait db-snapshot-available --db-snapshot-identifier "$x"
		say "purge the snapshot $x"
		run aws rds delete-db-snapshot --db-snapshot-identifier "$x" >/dev/null
	done
	for x in $(kept_backups); do
		say "purge the retained automated backup $x"
		run aws rds delete-db-instance-automated-backup --dbi-resource-id "$x" >/dev/null
	done
	for x in $(kept_log_groups); do
		say "purge the log group $x"
		run aws logs delete-log-group --log-group-name "$x"
	done
}

delete_free_enis() {
	local sg eni
	for sg in $(awk '$1=="AWS::EC2::SecurityGroup"{print $2}' "$1"); do
		for eni in $(aws ec2 describe-network-interfaces --filters "Name=group-id,Values=$sg" "Name=status,Values=available" \
			--query 'NetworkInterfaces[].NetworkInterfaceId' --output text); do
			run aws ec2 delete-network-interface --network-interface-id "$eni"
		done
	done
}

# cleanup deletes what the stack left behind. An environment that keeps its data keeps the
# database's snapshots and backups and the app's log group, which purge deletes.
cleanup() {
	local state=$1 id arn
	keeps || for id in $(awk '$1=="AWS::Logs::LogGroup"{print $2}' "$state"); do
		if [[ -n $(aws logs describe-log-groups --log-group-name-prefix "$id" \
			--query "logGroups[?logGroupName=='$id'].logGroupName" --output text) ]]; then
			say "delete the log group $id"
			run aws logs delete-log-group --log-group-name "$id"
		fi
	done
	keeps || for id in $(awk '$1=="AWS::RDS::DBInstance"{print $2}' "$state"); do
		for arn in $(aws rds describe-db-snapshots --db-instance-identifier "$id" --snapshot-type manual \
			--query 'DBSnapshots[].DBSnapshotIdentifier' --output text); do
			say "delete the database's snapshot $arn"
			run aws rds delete-db-snapshot --db-snapshot-identifier "$arn" >/dev/null
		done
		for arn in $(aws rds describe-db-instance-automated-backups --db-instance-identifier "$id" \
			--query 'DBInstanceAutomatedBackups[].DbiResourceId' --output text 2>/dev/null); do
			say "delete the database's retained automated backups"
			run aws rds delete-db-instance-automated-backup --dbi-resource-id "$arn" >/dev/null
		done
	done
	for id in $(awk '$1=="AWS::EC2::EIP"{print $2}' "$state"); do
		[[ $id == eipalloc-* ]] || id=$(aws ec2 describe-addresses --public-ips "$id" \
			--query 'Addresses[0].AllocationId' --output text 2>/dev/null || true)
		[[ $id == eipalloc-* ]] || continue
		if aws ec2 describe-addresses --allocation-ids "$id" >/dev/null 2>&1; then
			say "release the Elastic IP $id"
			run aws ec2 release-address --allocation-id "$id"
		fi
	done
	for arn in $(awk '$1=="AWS::SecretsManager::Secret"{print $2}' "$state"); do
		if aws secretsmanager describe-secret --secret-id "$arn" >/dev/null 2>&1; then
			say "delete the secret $arn now, not after its recovery window"
			run aws secretsmanager delete-secret --secret-id "$arn" --force-delete-without-recovery >/dev/null
		fi
	done
	for id in $(awk '$1=="AWS::Lambda::Function"{print $2}' "$state"); do
		if [[ -n $(aws logs describe-log-groups --log-group-name-prefix "/aws/lambda/$id" \
			--query "logGroups[?logGroupName=='/aws/lambda/$id'].logGroupName" --output text) ]]; then
			say "delete the log group /aws/lambda/$id"
			run aws logs delete-log-group --log-group-name "/aws/lambda/$id"
		fi
	done
	[[ ${DRY_RUN:-} == 1 ]] || rm -f "$state"
}

stack_up() {
	stack_setup
	local status
	status=$(stack_status)
	if [[ $status == NONE || $status == REVIEW_IN_PROGRESS ]]; then
		stack_deploy install
	else
		stack_deploy upgrade
	fi
}

dev_up() {
	dev_setup
	if release_exists; then dev_deploy upgrade; else dev_deploy install; fi
}

case $env/$phase in
dev/setup) dev_setup ;;
dev/install) dev_deploy install ;;
dev/upgrade) dev_deploy upgrade ;;
dev/status) dev_status ;;
dev/uninstall) dev_uninstall ;;
dev/teardown) dev_teardown ;;
dev/up) dev_up ;;
*/setup) stack_setup ;;
*/install) stack_deploy install ;;
*/upgrade) stack_deploy upgrade ;;
*/status) stack_status_report ;;
*/uninstall) say "n/a for $env: the stack is the app; env-teardown deletes it" ;;
*/teardown) stack_teardown ;;
*/up) stack_up ;;
esac
