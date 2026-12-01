#!/usr/bin/env bash
# Runs bedrock-fleet-web on this machine against a real report bucket, read-only: pull mode,
# a local SQLite database and the real AWS sign-in. Sign in from another terminal with
#   bedrock-fleet web login http://localhost:$PORT --profile $PROFILE
#
#   make web-local PROFILE=infra-dev [PORT=8080] [BUCKET=...] [NOW=2026-12-01T09:00:00Z]
#
# The app only reads the bucket (s3:ListBucket, s3:GetObject); it never writes to it.
set -euo pipefail
cd "$(dirname "$0")/.."

PROFILE=${PROFILE:-${AWS_PROFILE:-}}
PORT=${PORT:-8080}
if [[ -z $PROFILE ]]; then
	echo "Set PROFILE (or AWS_PROFILE) to a profile that can read the report bucket." >&2
	exit 2
fi
export AWS_PROFILE=$PROFILE

caller=$(aws sts get-caller-identity --query Arn --output text)
account=$(cut -d: -f5 <<<"$caller")
BUCKET=${BUCKET:-bedrock-reports-$account}
# The caller is the global admin: arn:aws:sts::<acct>:assumed-role/<role>/<session> becomes the
# role's ARN; an IAM user stays as it is.
if [[ $caller == *:assumed-role/* ]]; then
	role=$(cut -d/ -f2 <<<"$caller")
	caller="arn:aws:iam::$account:role/$role"
fi
GLOBAL_ROLES=${GLOBAL_ROLES:-$caller}
region=$(aws s3api get-bucket-location --bucket "$BUCKET" --query LocationConstraint --output text)
[[ $region == None || $region == null ]] && region=us-east-1

dir=${XDG_CACHE_HOME:-$HOME/.cache}/bedrock-fleet-web
mkdir -p "$dir"
secret_file=$dir/session-secret
[[ -s $secret_file ]] || (umask 077 && openssl rand -base64 48 >"$secret_file")

mkdir -p bin
go build -o bin/bedrock-fleet-web ./cmd/bedrock-fleet-web
go build -o bin/bedrock-fleet ./cmd/bedrock-fleet

export BEDROCK_FLEET_BUCKET=$BUCKET BEDROCK_FLEET_REGION=$region
export BEDROCK_FLEET_DATABASE_URL="sqlite:$dir/$PROFILE.db"
export BEDROCK_FLEET_BASE_URL=http://localhost:$PORT BEDROCK_FLEET_LISTEN=127.0.0.1:$PORT
export BEDROCK_FLEET_GLOBAL_ROLES=$GLOBAL_ROLES BEDROCK_FLEET_DISCOVER_QUEUE=false
BEDROCK_FLEET_SESSION_SECRET=$(cat "$secret_file")
export BEDROCK_FLEET_SESSION_SECRET
[[ -n ${NOW:-} ]] && export BEDROCK_FLEET_NOW=$NOW

cat >&2 <<MSG
bedrock-fleet-web on http://localhost:$PORT: bucket $BUCKET ($region), read-only, pull mode
global admin: $GLOBAL_ROLES
sign in:      bin/bedrock-fleet web login http://localhost:$PORT --profile $PROFILE
MSG
exec bin/bedrock-fleet-web serve
