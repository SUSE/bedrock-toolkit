#!/usr/bin/env bash
# Tests scripts/fleet-env.sh for staging and prod with a fake aws, crane and curl on PATH: no AWS
# or registry calls. The fakes log every call and answer from FAKE_* variables. Run: make env-test
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"

cat >"$tmp/bin/aws" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"$FAKE_LOG"
stack=prod
[[ "$*" == *bedrock-fleet-web-staging* ]] && stack=staging
case "$*" in
"sts get-caller-identity"*) echo "${FAKE_ACCOUNT:-123456789012}" ;;
"cloudformation describe-stacks"*StackStatus*)
	status=${FAKE_STATUS:-NONE}
	[[ $stack == staging ]] && status=${FAKE_STAGING_STATUS:-$status}
	[[ $status == NONE ]] && { echo "Stack does not exist" >&2; exit 254; }
	echo "$status" ;;
"cloudformation describe-stacks"*DatabaseSnapshot*) echo "${FAKE_CURRENT:-}" ;;
"cloudformation describe-stacks"*IpAllocationId*) echo "${FAKE_IP_ALLOC:-}" ;;
"cloudformation describe-stacks"*SecondIpAllocationId*) echo "${FAKE_SECOND_IP_ALLOC:-}" ;;
"cloudformation describe-stacks"*"'Image'"*)
	if [[ $stack == staging && -n ${FAKE_STAGING_IMAGE:-} ]]; then echo "$FAKE_STAGING_IMAGE"
	else echo "${FAKE_IMAGE:-None}"; fi ;;
"cloudformation describe-stacks"*"'bedrock-fleet:version'"*) echo "${FAKE_VERSION:-None}" ;;
"cloudformation describe-stacks"*"'bedrock-fleet:previous-image'"*) echo "${FAKE_PREVIOUS:-None}" ;;
"cloudformation describe-stacks"*LoadBalancerDnsName*) echo "nlb-$stack.elb.example.com" ;;
"cloudformation describe-stacks"*) echo "outputs" ;;
"cloudformation describe-stack-resources"*"AWS::ECS::Cluster"*) echo cluster-1 ;;
"cloudformation describe-stack-resources"*"AWS::ECS::Service"*) echo service-1 ;;
"cloudformation describe-stack-resources"*"AWS::RDS::DBInstance"*) echo bedrock-fleet-web-prod-database-abc123 ;;
"cloudformation describe-stack-resources"*)
	printf '%s\t%s\n' AWS::RDS::DBInstance bedrock-fleet-web-prod-database-abc123 AWS::EC2::EIP eipalloc-0123 \
		AWS::SecretsManager::Secret arn:aws:secretsmanager:us-west-2:123456789012:secret:db-xyz \
		AWS::Lambda::Function bedrock-fleet-web-prod-SetupFunction-Q1 AWS::EC2::SecurityGroup sg-0123 \
		AWS::Logs::LogGroup bedrock-fleet-web-prod-Logs-L1 AWS::ECS::Cluster c ;;
"cloudformation create-change-set"*)
	file=$(sed -nE 's/.*--parameters file:\/\/([^ ]+).*/\1/p' <<<"$*")
	tr -d '\n' <"$file" >>"$FAKE_LOG"; echo >>"$FAKE_LOG" ;;
"cloudformation wait change-set-create-complete"*) exit "${FAKE_CS_FAIL:-0}" ;;
"cloudformation describe-change-set"*StatusReason*) echo "${FAKE_CS_REASON:-}" ;;
"cloudformation describe-change-set"*)
	printf '%b\n' "${FAKE_CHANGES:-Modify\tAWS::ECS::TaskDefinition\tTaskDefinition\tTrue\nModify\tAWS::RDS::DBInstance\tDatabase\tFalse}" ;;
"cloudformation wait stack-"*) exit "${FAKE_WAIT_FAIL:-0}" ;;
"ecs describe-services"*) echo "${FAKE_ROLLOUT:-COMPLETED}" ;;
"iam get-role"*) [[ -z ${FAKE_NO_SLR:-} ]] ;;
"s3api get-bucket-location"*) echo "${FAKE_BUCKET_REGION:-us-west-2}" ;;
"ec2 describe-subnets"*) echo "${FAKE_SUBNET_VPCS:-vpc-0123456789	vpc-0123456789}" ;;
"ec2 describe-addresses"*) [[ -z ${FAKE_NO_EIP:-} ]] ;;
"rds describe-db-snapshots --snapshot-type manual --query sort_by"*) echo "${FAKE_NEWEST:-None	None}" ;;
"rds describe-db-snapshots --snapshot-type manual"*) echo "${FAKE_KEPT:-}" ;;
"rds describe-db-snapshots --db-instance-identifier"*) echo "${FAKE_DB_SNAPSHOTS:-}" ;;
"rds describe-db-snapshots --db-snapshot-identifier"*Status,*) echo "available	2026-11-30T09:58:38Z	arn:aws:kms:us-west-2:123456789012:key/k1" ;;
"rds describe-db-snapshots --db-snapshot-identifier"*)
	if [[ -n ${FAKE_NOT_AVAILABLE:-} && "$*" == *"$FAKE_NOT_AVAILABLE"* ]]; then echo creating; else echo available; fi ;;
"rds describe-db-instances"*) echo True ;;
"rds describe-db-instance-automated-backups"*) echo "${FAKE_BACKUPS:-}" ;;
"rds wait db-instance-available"*) exit "${FAKE_DB_WAIT_FAIL:-0}" ;;
"rds wait"*) ;;
"kms describe-key"*) echo "${FAKE_KEY_STATE:-Enabled}" ;;
"logs describe-log-groups --log-group-name-prefix /aws/lambda/bedrock-fleet-web-prod- "*) echo "/aws/lambda/bedrock-fleet-web-prod-SetupFunction-Q1" ;;
"logs describe-log-groups --log-group-name-prefix bedrock-fleet-web-prod- "*) echo "bedrock-fleet-web-prod-Logs-OLD	bedrock-fleet-web-prod-2-Logs-X" ;;
"logs describe-log-groups --log-group-name-prefix /aws/lambda/"*) echo "/aws/lambda/bedrock-fleet-web-prod-SetupFunction-Q1" ;;
"logs describe-log-groups --log-group-name-prefix bedrock-fleet-web-prod-Logs-L1"*) echo "bedrock-fleet-web-prod-Logs-L1" ;;
"ec2 describe-addresses"* | "secretsmanager describe-secret"*) echo ok ;;
"ec2 describe-network-interfaces"*) ;;
*) ;; # the commands that change something: logged only
esac
EOF
cat >"$tmp/bin/crane" <<'EOF'
#!/usr/bin/env bash
echo "crane $*" >>"$FAKE_LOG"
[[ -z ${FAKE_NO_IMAGE:-} ]] && echo "${FAKE_DIGEST:-sha256:aaaa}"
EOF
cat >"$tmp/bin/curl" <<'EOF'
#!/usr/bin/env bash
echo "curl $*" >>"$FAKE_LOG"
case "$*" in
*/healthz*) echo "{\"status\":\"${FAKE_HEALTH:-ok}\",\"version\":\"${FAKE_RUNNING:-v1.2.4}\"}" ;;
*/readyz*) echo ok ;;
esac
EOF
chmod +x "$tmp/bin/"*

cat >"$tmp/settings.env" <<'EOF'
PROFILE=fake
ACCOUNT=123456789012
REGION=us-west-2
STACK=bedrock-fleet-web-prod
VERSION=v1.2.4
IMAGE_REPO=ghcr.io/example/bedrock-fleet-web
BUCKET=bedrock-reports-123456789012
GLOBAL_ROLES=arn:aws:iam::123456789012:role/Admin
VPC_ID=vpc-0123456789
PUBLIC_SUBNET_IDS=subnet-01,subnet-02
DATABASE_SUBNET_IDS=subnet-03,subnet-04
DOMAIN_NAME=fleet.example.com
RETAIN_ON_DELETE=true
EOF
sed -e 's/^STACK=.*/STACK=bedrock-fleet-web-staging/' -e 's/^RETAIN_ON_DELETE=.*/RETAIN_ON_DELETE=false/' \
	-e 's/^DOMAIN_NAME=.*/DOMAIN_NAME=staging.example.com/' "$tmp/settings.env" >"$tmp/staging.env"

fails=0 log=$tmp/aws.log out=$tmp/out
# fleet runs the script with a fresh call log; the FAKE_* and settings come as VAR=value words.
fleet() {
	: >"$log"
	env -i PATH="$tmp/bin:$PATH" HOME="$tmp/home" FAKE_LOG="$log" ENV_FILE="$tmp/settings.env" POLL=0 "$@" \
		</dev/null >"$out" 2>&1
	local status=$?
	cat "$log" >>"$tmp/all.log"
	return $status
}
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1"; sed 's/^/     | /' "$out"; fails=$((fails + 1)); }
expect() { # expect <name> <status: 0|fail> <command...>
	local name=$1 want=$2
	shift 2
	fleet "$@"
	local got=$?
	if [[ $want == 0 && $got -ne 0 ]] || [[ $want == fail && $got -eq 0 ]]; then
		bad "$name (exit $got)"
		return 1
	fi
}
called() { grep -qE -- "$1" "$log"; }
said() { grep -qE -- "$1" "$out"; }
check() { # check <name> <condition...>
	local name=$1
	shift
	if "$@"; then ok "$name"; else bad "$name: $*"; fi
}
# before <a> <b>: the first call matching a comes before the first matching b.
before() {
	local a b
	a=$(grep -nE -- "$1" "$log" | head -1 | cut -d: -f1) b=$(grep -nE -- "$2" "$log" | head -1 | cut -d: -f1)
	[[ -n $a && -n $b && $a -lt $b ]]
}
mutations='^(cloudformation (deploy|delete-stack|create-change-set|execute-change-set)|rds (modify|delete|create)|ec2 (release|delete)|secretsmanager delete|logs delete|iam create)'
image='ghcr.io/example/bedrock-fleet-web:v1.2.4@sha256:aaaa'
prod=(CONFIRM=bedrock-fleet-web-prod)
up=(FAKE_STATUS=UPDATE_COMPLETE FAKE_VERSION=v1.2.3 FAKE_IMAGE=ghcr.io/example/bedrock-fleet-web:v1.2.3@sha256:old0)

sh=scripts/fleet-env.sh

# Settings
expect "example settings refused" fail PROFILE=fake ENV_FILE=deploy/envs/staging.env "$sh" up staging &&
	check "example settings refused" said 'example value'
expect "other account refused" fail FAKE_ACCOUNT=999999999999 "$sh" setup prod &&
	check "other account refused" said 'is in account 999999999999'
sed 's/^PROFILE=.*/PROFILE=/' "$tmp/settings.env" >"$tmp/noprofile.env"
expect "no profile and no ambient creds refused" fail ENV_FILE="$tmp/noprofile.env" "$sh" setup prod &&
	check "missing profile without ambient creds is refused" said 'set PROFILE'
expect "ambient creds without PROFILE" 0 ENV_FILE="$tmp/noprofile.env" AWS_ACCESS_KEY_ID=AKIAFAKE AWS_SECRET_ACCESS_KEY=secret \
	"${prod[@]}" "${up[@]}" FORCE=1 "$sh" upgrade prod &&
	check "ambient AWS credentials work without PROFILE" called 'execute-change-set'
expect "ambient creds other account refused" fail ENV_FILE="$tmp/noprofile.env" AWS_WEB_IDENTITY_TOKEN_FILE=/tmp/token \
	FAKE_ACCOUNT=999999999999 "$sh" setup prod &&
	check "ambient creds account mismatch omits empty profile" said 'the AWS credentials are in account 999999999999'

# Setup
expect "setup" 0 FAKE_NO_SLR=1 "$sh" setup staging &&
	check "setup checks the account and makes the ECS role" bash -c "
		grep -q 'iam create-service-linked-role --aws-service-name ecs.amazonaws.com' '$log' &&
		grep -q 's3api get-bucket-location' '$log' && grep -q 'ec2 describe-subnets --subnet-ids subnet-01 subnet-02 subnet-03 subnet-04' '$log' &&
		grep -q 'crane digest ghcr.io/example/bedrock-fleet-web:v1.2.4' '$log' && grep -q '$image' '$out' &&
		! grep -q create-change-set '$log'"
expect "setup: bucket elsewhere" fail FAKE_BUCKET_REGION=eu-west-1 "$sh" setup staging &&
	check "setup refuses a bucket in another region" said 'is in eu-west-1'
expect "setup: subnet elsewhere" fail "FAKE_SUBNET_VPCS=vpc-0123456789	vpc-other" "$sh" setup staging &&
	check "setup refuses subnets of another VPC" said "aren't all in vpc-0123456789"
expect "VERSION=latest" fail VERSION=latest "$sh" setup staging && check "VERSION=latest refused" said 'not a version|isn.t a version'
expect "no image" fail FAKE_NO_IMAGE=1 "$sh" setup staging && check "a missing image is refused" said "can't find the image"
expect "moved tag" fail VERSION=v1.2.4@sha256:bbbb "$sh" setup staging && check "a moved tag is refused" said 'not the pinned sha256:bbbb'

# Install
expect "staging install" 0 ENV_FILE="$tmp/staging.env" "$sh" install staging &&
	check "staging install: change set at a digest, then checks" bash -c "
		grep -q 'create-change-set .*--change-set-type CREATE .*CAPABILITY_AUTO_EXPAND' '$log' &&
		grep -q '\"Image\", \"ParameterValue\": \"$image\"' '$log' && grep -q '\"RetainOnDelete\", \"ParameterValue\": \"false\"' '$log' &&
		grep -q '\"DatabaseSnapshot\", \"ParameterValue\": \"\"' '$log' && grep -q 'Key=bedrock-fleet:version,Value=v1.2.4' '$log' &&
		grep -q 'execute-change-set' '$log' && grep -q 'wait stack-create-complete' '$log' && grep -q 'ecs describe-services' '$log' &&
		grep -q 'curl .*--connect-to staging.example.com:443:nlb-staging.elb.example.com:443 https://staging.example.com/healthz' '$log' &&
		grep -q 'curl .*/readyz' '$log' && ! grep -q sort_by '$log'"
expect "install over a stack" fail "${up[@]}" ENV_FILE="$tmp/staging.env" "$sh" install staging &&
	check "install refuses an existing stack" bash -c "! grep -q create-change-set '$log' && grep -q 'use env-upgrade' '$out'"
expect "prod install restores the newest" 0 "${prod[@]}" FORCE=1 \
	"FAKE_NEWEST=bedrock-fleet-web-prod-snapshot-database-old1	2026-11-30T09:58:38Z" "$sh" install prod &&
	check "prod install restores the newest" bash -c "
		grep -q '\"DatabaseSnapshot\", \"ParameterValue\": \"bedrock-fleet-web-prod-snapshot-database-old1\"' '$log' &&
		grep -q 'RetainOnDelete\", \"ParameterValue\": \"true' '$log' && grep -q 'restore the database from bedrock-fleet-web-prod-snapshot-database-old1' '$out'"
expect "prod install without a snapshot" 0 "${prod[@]}" FORCE=1 "$sh" install prod &&
	check "prod install without a snapshot starts empty" bash -c "grep -q 'DatabaseSnapshot\", \"ParameterValue\": \"\"' '$log' && grep -q 'no kept snapshot' '$out'"
expect "prod install RESTORE=none" 0 "${prod[@]}" FORCE=1 RESTORE=none FAKE_NEWEST=snap-x "$sh" install prod &&
	check "prod install RESTORE=none starts empty" bash -c "grep -q 'DatabaseSnapshot\", \"ParameterValue\": \"\"' '$log' && ! grep -q sort_by '$log'"
expect "prod install RESTORE=<id>" 0 "${prod[@]}" FORCE=1 RESTORE=my-snap "$sh" install prod &&
	check "prod install RESTORE=<id>" called 'DatabaseSnapshot", "ParameterValue": "my-snap"'
expect "prod install: key disabled" fail "${prod[@]}" FORCE=1 RESTORE=my-snap FAKE_KEY_STATE=PendingDeletion "$sh" install prod &&
	check "prod install refuses a disabled key" bash -c "! grep -q 'create-change-set' '$log' && grep -q PendingDeletion '$out'"
expect "prod install without CONFIRM" fail FORCE=1 "$sh" install prod &&
	check "prod install without CONFIRM discards the change set" bash -c "
		! grep -q execute-change-set '$log' && grep -q 'delete-change-set' '$log' && grep -q 'delete-stack --stack-name bedrock-fleet-web-prod' '$log'"

# Upgrade
expect "staging upgrade" 0 "${up[@]}" FAKE_CURRENT=snap-a ENV_FILE="$tmp/staging.env" "$sh" upgrade staging &&
	check "staging upgrade keeps the snapshot, says the previous version" bash -c "
		grep -q 'create-change-set .*--change-set-type UPDATE' '$log' && grep -q 'DatabaseSnapshot\", \"ParameterValue\": \"snap-a\"' '$log' &&
		grep -q 'previous-image,Value=ghcr.io/example/bedrock-fleet-web:v1.2.3@sha256:old0' '$log' &&
		grep -q 'version: v1.2.3 -> v1.2.4' '$out' && grep -q 'roll back with: make env-upgrade ENV=staging VERSION=v1.2.3' '$out' &&
		! grep -q create-db-snapshot '$log'"
expect "settings-only upgrade" 0 FAKE_STATUS=UPDATE_COMPLETE FAKE_VERSION=v1.2.4 FAKE_IMAGE=ghcr.io/example/bedrock-fleet-web:v1.2.4@sha256:aaaa \
	FAKE_PREVIOUS=ghcr.io/example/bedrock-fleet-web:v1.2.3@sha256:old0 FAKE_CURRENT=snap-a ENV_FILE="$tmp/staging.env" "$sh" upgrade staging &&
	check "an upgrade to the same image keeps the rollback target" called 'previous-image,Value=ghcr.io/example/bedrock-fleet-web:v1.2.3@sha256:old0'
expect "upgrade without a stack" fail ENV_FILE="$tmp/staging.env" "$sh" upgrade staging && check "upgrade needs a stack" said 'env-install'
expect "upgrade: another snapshot" fail "${up[@]}" FAKE_CURRENT=snap-a RESTORE=snap-b ENV_FILE="$tmp/staging.env" "$sh" upgrade staging &&
	check "upgrade refuses another snapshot" bash -c "! grep -q create-change-set '$log' && grep -q 'replace its database' '$out'"
expect "preflight" fail "${up[@]}" "FAKE_CHANGES=Modify\tAWS::ECS::TaskDefinition\tTaskDefinition\tTrue\nModify\tAWS::RDS::DBInstance\tDatabase\tTrue" \
	ENV_FILE="$tmp/staging.env" "$sh" upgrade staging &&
	check "preflight refuses to replace the database" bash -c "
		! grep -q execute-change-set '$log' && grep -q delete-change-set '$log' && ! grep -q 'delete-stack' '$log' && grep -q 'replace or remove data' '$out'"
expect "preflight: removed EIP" fail "${up[@]}" "FAKE_CHANGES=Remove\tAWS::EC2::EIP\tIp\tNone" ENV_FILE="$tmp/staging.env" "$sh" upgrade staging &&
	check "preflight refuses to remove an Elastic IP" bash -c "! grep -q execute-change-set '$log'"
expect "no changes" 0 "${up[@]}" FAKE_CS_FAIL=1 "FAKE_CS_REASON=The submitted information didn't contain changes." \
	ENV_FILE="$tmp/staging.env" "$sh" upgrade staging &&
	check "no changes still checks the app" bash -c "! grep -q execute-change-set '$log' && grep -q 'curl .*/healthz' '$log' && grep -q 'no changes' '$out'"
expect "rollback by the circuit breaker" fail "${up[@]}" FAKE_ROLLOUT=FAILED ENV_FILE="$tmp/staging.env" "$sh" upgrade staging &&
	check "a circuit-breaker rollback fails loudly" said 'circuit breaker rolled it back'
expect "old version still runs" fail "${up[@]}" FAKE_RUNNING=v1.2.3 ENV_FILE="$tmp/staging.env" "$sh" upgrade staging &&
	check "the wrong running version fails" said "runs version 'v1.2.3', not v1.2.4"
expect "failed update" fail "${up[@]}" FAKE_WAIT_FAIL=1 ENV_FILE="$tmp/staging.env" "$sh" upgrade staging &&
	check "a failed update shows the events" bash -c "grep -q describe-stack-events '$log' && grep -q \"didn't upgrade\" '$out'"
grep -v '^DOMAIN_NAME=' "$tmp/staging.env" >"$tmp/nodomain.env"
expect "http without domain checks load balancer" 0 "${up[@]}" BASE_URL="http://localhost:18080" ENV_FILE="$tmp/nodomain.env" "$sh" status staging &&
	check "without a domain, localhost BASE_URL checks the NLB on port 80" bash -c "grep -q 'curl .*http://nlb-staging.elb.example.com/healthz' '$log'"
expect "setup refuses missing EIP" fail "${prod[@]}" FAKE_NO_EIP=1 IP_ALLOCATION_ID=eipalloc-0abc "$sh" setup prod &&
	check "setup checks IP_ALLOCATION_ID exists" said "can't find the Elastic IP allocation eipalloc-0abc"
expect "install passes pinned EIP" 0 "${prod[@]}" FORCE=1 RESTORE=none IP_ALLOCATION_ID=eipalloc-0abc "$sh" install prod &&
	check "install passes IpAllocationId" bash -c "grep -q '\"IpAllocationId\", \"ParameterValue\": \"eipalloc-0abc\"' '$log'"
expect "upgrade skips pinned EIP when stack owns Ip" 0 "${prod[@]}" "${up[@]}" FORCE=1 IP_ALLOCATION_ID=eipalloc-0abc "$sh" upgrade prod &&
	check "upgrade of stack owning its own Ip does not flip NewIp" bash -c "! grep -q '\"IpAllocationId\"' '$log' && grep -q 'pinned for reinstall' '$out'"
expect "upgrade keeps pinned EIP when stack already uses it" 0 "${prod[@]}" "${up[@]}" FORCE=1 FAKE_IP_ALLOC=eipalloc-0abc IP_ALLOCATION_ID=eipalloc-0abc "$sh" upgrade prod &&
	check "upgrade of stack created with IpAllocationId keeps passing it" bash -c "grep -q '\"IpAllocationId\", \"ParameterValue\": \"eipalloc-0abc\"' '$log'"

# Promotion to prod
expect "prod: no staging" fail "${prod[@]}" "${up[@]}" "$sh" upgrade prod &&
	check "prod needs staging's word" bash -c "! grep -q create-change-set '$log' && grep -q STAGING_ENV_FILE '$out'"
expect "prod: staging runs it" 0 "${prod[@]}" "${up[@]}" STAGING_ENV_FILE="$tmp/staging.env" FAKE_STAGING_IMAGE="$image" "$sh" upgrade prod &&
	check "prod takes what staging runs healthy" bash -c "grep -q 'staging runs sha256:aaaa healthy' '$out' && grep -q execute-change-set '$log'"
expect "prod: staging runs another" fail "${prod[@]}" "${up[@]}" STAGING_ENV_FILE="$tmp/staging.env" \
	FAKE_STAGING_IMAGE=ghcr.io/example/bedrock-fleet-web:v1.2.5@sha256:cccc "$sh" upgrade prod &&
	check "prod refuses what staging doesn't run" bash -c "! grep -q create-change-set '$log' && grep -q 'upgrade staging first' '$out'"
expect "prod: staging unhealthy" fail "${prod[@]}" "${up[@]}" STAGING_ENV_FILE="$tmp/staging.env" FAKE_STAGING_IMAGE="$image" FAKE_STAGING_STATUS=UPDATE_ROLLBACK_COMPLETE "$sh" upgrade prod &&
	check "prod refuses when staging isn't healthy" bash -c "! grep -q create-change-set '$log'"
expect "prod: FORCE" 0 "${prod[@]}" "${up[@]}" FORCE=1 "$sh" upgrade prod && check "FORCE=1 skips the staging check" said 'FORCE=1'
expect "prod: rollback" 0 "${prod[@]}" "${up[@]}" FAKE_PREVIOUS=ghcr.io/example/bedrock-fleet-web:v1.2.4@sha256:aaaa "$sh" upgrade prod &&
	check "prod takes back the image it ran before" said 'a rollback'

# Prod snapshots and rotation
expect "prod upgrade snapshot" 0 "${prod[@]}" "${up[@]}" FORCE=1 \
	"FAKE_KEPT=bedrock-fleet-web-prod-snapshot-database-old1	bedrock-fleet-web-prod-snapshot-preupgrade-old2" "$sh" upgrade prod &&
	check "prod upgrade snapshots first and keeps only the newest" bash -c "
		grep -q 'rds create-db-snapshot --db-instance-identifier bedrock-fleet-web-prod-database-abc123 --db-snapshot-identifier bedrock-fleet-web-prod-snapshot-preupgrade-' '$log' &&
		grep -q 'rds delete-db-snapshot --db-snapshot-identifier bedrock-fleet-web-prod-snapshot-database-old1' '$log' &&
		grep -q 'rds delete-db-snapshot --db-snapshot-identifier bedrock-fleet-web-prod-snapshot-preupgrade-old2' '$log' &&
		! grep -qE 'delete-db-snapshot --db-snapshot-identifier bedrock-fleet-web-prod-snapshot-preupgrade-[0-9]' '$log'" &&
	check "the database is available before snapshotting, and the snapshot before rotation and update" bash -c "
		cd '$tmp' && source /dev/stdin <<<'$(declare -f before); log=$log' &&
		before 'rds wait db-instance-available --db-instance-identifier bedrock-fleet-web-prod-database-abc123' 'rds create-db-snapshot' &&
		before 'rds create-db-snapshot' 'rds wait db-snapshot-available' &&
		before 'rds wait db-snapshot-available' 'delete-db-snapshot' && before 'delete-db-snapshot' 'execute-change-set'"
expect "prod upgrade waits for db available before snapshot" fail "${prod[@]}" "${up[@]}" FORCE=1 FAKE_DB_WAIT_FAIL=1 "$sh" upgrade prod &&
	check "if the database never becomes available, no snapshot or update runs" bash -c "
		! grep -qE 'create-db-snapshot|execute-change-set' '$log' && grep -q 'wait for the database .* to be available' '$out'"
expect "prod upgrade SNAPSHOT=0" 0 "${prod[@]}" "${up[@]}" FORCE=1 SNAPSHOT=0 FAKE_KEPT=bedrock-fleet-web-prod-snapshot-database-old1 "$sh" upgrade prod &&
	check "SNAPSHOT=0 takes none and deletes none" bash -c "! grep -qE 'create-db-snapshot|delete-db-snapshot' '$log' && grep -q execute-change-set '$log'"
expect "rotation waits for available" fail "${prod[@]}" "${up[@]}" FORCE=1 FAKE_NOT_AVAILABLE=preupgrade-2 \
	FAKE_KEPT=bedrock-fleet-web-prod-snapshot-database-old1 "$sh" upgrade prod &&
	check "no older snapshot goes before the new one is available" bash -c "! grep -q delete-db-snapshot '$log' && ! grep -q execute-change-set '$log'"
expect "prod upgrade without CONFIRM" fail "${up[@]}" FORCE=1 "$sh" upgrade prod &&
	check "prod upgrade without CONFIRM changes nothing" bash -c "! grep -qE 'execute-change-set|create-db-snapshot' '$log' && grep -q delete-change-set '$log'"

# Teardown
expect "prod down without CONFIRM" fail FAKE_STATUS=UPDATE_COMPLETE "$sh" down prod &&
	check "prod down without CONFIRM deletes nothing" bash -c "! grep -qE '$mutations' '$log'"
expect "prod teardown wrong CONFIRM" fail FAKE_STATUS=UPDATE_COMPLETE CONFIRM=bedrock-fleet-web-staging "$sh" teardown prod &&
	check "prod teardown with the wrong CONFIRM deletes nothing" bash -c "! grep -qE '$mutations' '$log'"
expect "prod teardown" 0 FAKE_STATUS=UPDATE_COMPLETE "${prod[@]}" FAKE_DB_SNAPSHOTS=final-1 \
	"FAKE_NEWEST=bedrock-fleet-web-prod-snapshot-database-new1	2099-01-01T00:00:00.000Z" \
	"FAKE_KEPT=bedrock-fleet-web-prod-snapshot-database-old1	bedrock-fleet-web-prod-snapshot-database-new1" "$sh" teardown prod &&
	check "prod teardown keeps the newest snapshot and the app log" bash -c "
		grep -q 'cloudformation delete-stack --stack-name bedrock-fleet-web-prod' '$log' &&
		grep -q 'rds modify-db-instance .*--no-deletion-protection' '$log' &&
		grep -q 'ec2 release-address --allocation-id eipalloc-0123' '$log' &&
		grep -q 'secretsmanager delete-secret .*--force-delete-without-recovery' '$log' &&
		grep -q 'logs delete-log-group --log-group-name /aws/lambda/bedrock-fleet-web-prod-SetupFunction-Q1' '$log' &&
		grep -q 'rds wait db-snapshot-available --db-snapshot-identifier bedrock-fleet-web-prod-snapshot-database-new1' '$log' &&
		grep -q 'rds delete-db-snapshot --db-snapshot-identifier bedrock-fleet-web-prod-snapshot-database-old1' '$log' &&
		! grep -q 'delete-db-snapshot --db-snapshot-identifier bedrock-fleet-web-prod-snapshot-database-new1' '$log' &&
		! grep -q 'delete-db-instance-automated-backup' '$log' &&
		! grep -q 'delete-log-group --log-group-name bedrock-fleet-web-prod-Logs' '$log' &&
		grep -q 'replace bedrock-fleet-web-prod-snapshot-database-old1' '$out'"
expect "prod teardown, no new snapshot" 0 FAKE_STATUS=UPDATE_COMPLETE "${prod[@]}" \
	"FAKE_NEWEST=bedrock-fleet-web-prod-snapshot-database-old1	2001-01-01T00:00:00.000Z" \
	FAKE_KEPT=bedrock-fleet-web-prod-snapshot-database-old1 "$sh" teardown prod &&
	check "without a new final snapshot, the old one stays" bash -c "! grep -q delete-db-snapshot '$log' && grep -q 'no final snapshot' '$out'"
expect "prod teardown PURGE" 0 FAKE_STATUS=UPDATE_COMPLETE "${prod[@]}" PURGE=1 \
	FAKE_KEPT=bedrock-fleet-web-prod-snapshot-database-old1 FAKE_BACKUPS=db-RESOURCE1 "$sh" teardown prod &&
	check "prod teardown PURGE lists, then deletes what was kept" bash -c "
		grep -q 'purge   bedrock-fleet-web-prod-snapshot-database-old1' '$out' &&
		grep -q 'rds delete-db-snapshot --db-snapshot-identifier bedrock-fleet-web-prod-snapshot-database-old1' '$log' &&
		grep -q 'rds delete-db-instance-automated-backup --dbi-resource-id db-RESOURCE1' '$log' &&
		grep -q 'logs delete-log-group --log-group-name bedrock-fleet-web-prod-Logs-OLD' '$log' &&
		! grep -q 'bedrock-fleet-web-prod-2-Logs' '$log'"
expect "staging teardown PURGE without CONFIRM" fail RETAIN_ON_DELETE=false PURGE=1 FAKE_STATUS=UPDATE_COMPLETE "$sh" teardown staging &&
	check "staging teardown PURGE needs CONFIRM" bash -c "! grep -qE '$mutations' '$log'"
expect "staging teardown" 0 RETAIN_ON_DELETE=false FAKE_STATUS=UPDATE_COMPLETE FAKE_DB_SNAPSHOTS=final-1 "$sh" teardown staging &&
	check "staging teardown keeps nothing" bash -c "
		grep -q 'rds delete-db-snapshot --db-snapshot-identifier final-1' '$log' &&
		grep -q 'logs delete-log-group --log-group-name bedrock-fleet-web-prod-Logs-L1' '$log'"

# Status, uninstall, up, dry runs
expect "status" 0 "${up[@]}" FAKE_KEPT=bedrock-fleet-web-prod-snapshot-database-old1 "$sh" status prod &&
	check "status shows the version, health and snapshots" bash -c "
		grep -q 'version   v1.2.3' '$out' && grep -q 'v1.2.4' '$out' && grep -q 'snapshot  bedrock-fleet-web-prod-snapshot-database-old1' '$out' &&
		! grep -qE '$mutations' '$log'"
expect "uninstall" 0 "$sh" uninstall prod && check "uninstall is n/a for a stack" said 'n/a'
expect "up, new" 0 ENV_FILE="$tmp/staging.env" "$sh" up staging &&
	check "up installs a new stack" bash -c "grep -q 'crane digest' '$log' && grep -q 'change-set-type CREATE' '$log'"
expect "up, existing" 0 "${up[@]}" ENV_FILE="$tmp/staging.env" "$sh" up staging &&
	check "up upgrades an existing stack" called 'change-set-type UPDATE'
expect "prod upgrade DRY_RUN" 0 DRY_RUN=1 "${up[@]}" FORCE=1 FAKE_KEPT=bedrock-fleet-web-prod-snapshot-database-old1 "$sh" upgrade prod &&
	check "DRY_RUN upgrade prints every change and makes none" bash -c "
		! grep -qE '$mutations' '$log' && grep -q '+ aws cloudformation create-change-set' '$out' &&
		grep -q '+ aws rds create-db-snapshot' '$out' && grep -q '+ aws rds delete-db-snapshot' '$out' &&
		grep -q '+ aws cloudformation execute-change-set' '$out' && grep -q 'ParameterValue' '$out'"
expect "prod teardown DRY_RUN" 0 DRY_RUN=1 FAKE_STATUS=UPDATE_COMPLETE PURGE=1 \
	FAKE_KEPT=bedrock-fleet-web-prod-snapshot-database-old1 "$sh" teardown prod &&
	check "DRY_RUN teardown prints and changes nothing" bash -c "! grep -qE '$mutations' '$log' && grep -q '+ aws cloudformation delete-stack' '$out'"

check "never changes S3" bash -c "! grep -qE '^s3 |^s3api (put|delete|create)' '$tmp/all.log'"
if [[ $fails -eq 0 ]]; then echo "PASS"; else echo "$fails failed"; exit 1; fi
