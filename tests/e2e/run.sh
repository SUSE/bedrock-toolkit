#!/bin/bash
# Runs an e2e suite in a container. Builds the CLIs and bedrock-fleet-web for Linux first.
#
#   ./run.sh <suite> [robot options...]
#       suites: cli account users user-access iam-user usage web-search billing web, or "fast"
#       (all but billing, web-search and web)
#   ./run.sh web-preview the web suite's seeded app to click through, until Ctrl-C: global admin on
#                        http://127.0.0.1:8088, group admin on http://localhost:8089
#   ./run.sh shell       a shell in the test container, for debugging
#   ./run.sh build       rebuild the images
#
#   Variable file: config/$USER.py, or E2E_CONFIG=<file> (not needed for cli and web).
#   Reports: results/<suite>-<UTC time>/report.html; results/latest points to the newest.
#   Needs Docker (or E2E_RUNTIME=podman); Go on the host is optional (else a golang image builds).
#   ~/.aws is mounted into the container. Every suite but cli and web uses a real AWS account; web
#   runs in its own image (Dockerfile.web: Playwright's, with Chromium) against a fake S3, next to
#   a Keycloak container as the identity provider, on a network of their own.
#   Examples: ./run.sh cli    ./run.sh users --test "Pause*"    ./run.sh billing --include phase1
set -euo pipefail
cd "$(dirname "$0")"
here=$PWD
repo=$(cd ../.. && pwd)
runtime=${E2E_RUNTIME:-docker}
image=bedrock-e2e:$(cat Dockerfile requirements.txt | shasum | cut -c1-12)

usage() { sed -n '2,18p' "$0" | sed 's/^# \{0,1\}//'; exit 1; }
die() { echo "error: $*" >&2; exit 1; }
web_image=bedrock-e2e-web:$(cat Dockerfile.web requirements-web.txt | shasum | cut -c1-12)
# The web suite's identity provider, pinned by digest (26.8.2, multi-arch).
keycloak_image=quay.io/keycloak/keycloak:26.8.2@sha256:7e66a96e4739239070aeaf72e4c5decf0f7f682cfc725b9f7ea2b336eaba38b3
build_image() { "$runtime" build -t "$image" .; }
build_web_image() { "$runtime" build -t "$web_image" -f Dockerfile.web .; }

arch() {
  local a
  a=$("$runtime" info --format '{{.Architecture}}' 2>/dev/null || "$runtime" info --format '{{.Host.Arch}}')
  case "$a" in
    x86_64|amd64) echo amd64 ;;
    aarch64|arm64) echo arm64 ;;
    *) die "unknown container architecture $a" ;;
  esac
}

build_clis() {
  local goarch build
  goarch=$(arch)
  build="go generate ./... && for c in bedrock-admin bedrock bedrock-fleet bedrock-fleet-web; do
    CGO_ENABLED=0 GOOS=linux GOARCH=$goarch go build -o tests/e2e/bin/\$c ./cmd/\$c || exit 1; done"
  echo "Building bedrock-admin, bedrock, bedrock-fleet and bedrock-fleet-web for linux/$goarch"
  if command -v go >/dev/null; then
    (cd "$repo" && sh -c "$build")
  else
    local v
    v=$(sed -n 's/^go \([0-9.]*\)$/\1/p' "$repo/go.mod")
    "$runtime" run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/tmp/go-cache -e GOPATH=/tmp/go \
      -v "$repo:/src" -w /src "golang:$v" sh -c "$build"
  fi
}

suite=${1:-}; shift || true
extra=()
case "$suite" in
  cli|account|users|user-access|iam-user|usage|web-search|billing) target=suites/$suite.robot ;;
  web|web-preview) target=suites/web.robot ;;
  fast) target=suites; extra=(--exclude billing --exclude web-search --exclude web) ;;
  shell) target= ;;
  build) build_image; build_web_image; exit ;;
  *) usage ;;
esac
command -v "$runtime" >/dev/null || die "$runtime is not installed"
build_clis

if [ "$suite" = web ] || [ "$suite" = web-preview ]; then
  # No AWS: no ~/.aws and no variable file. Ports are published on the host's loopback only.
  "$runtime" image inspect "$web_image" >/dev/null 2>&1 || build_web_image
  mkdir -p results
  run=("$runtime" run --rm -i --init --user "$(id -u):$(id -g)" -v "$repo:/work:ro"
    -v "$here/results:/work/tests/e2e/results" -e E2E_BIN=/work/tests/e2e/bin)
  if [ "$suite" = web-preview ]; then
    tty=(); [ -t 0 ] && [ -t 1 ] && tty=(-t)
    exec "${run[@]}" ${tty[@]+"${tty[@]}"} -p 127.0.0.1:8088:8088 -p 127.0.0.1:8089:8089 -e PREVIEW_FORWARD=1 \
      "$web_image" python3 lib/FleetWeb.py preview
  fi
  # Keycloak with the test realm, reachable as http://keycloak:8080 from the test container only.
  # Its admin password is new each run; the realm is imported fresh, so every run starts the same.
  out=results/web-$(date -u +%Y%m%dT%H%M%SZ)
  mkdir -p "$out"
  ln -sfn "$(basename "$out")" results/latest
  net=bedrock-e2e-web-$$ kc=bedrock-e2e-keycloak-$$
  kc_password=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
  # shellcheck disable=SC2329 # run by the trap
  cleanup() {
    "$runtime" logs "$kc" >"$out/keycloak.log" 2>&1 || true
    "$runtime" rm -f "$kc" >/dev/null 2>&1 || true
    "$runtime" network rm "$net" >/dev/null 2>&1 || true
  }
  trap cleanup EXIT
  "$runtime" network create "$net" >/dev/null
  "$runtime" run -d --rm --name "$kc" --network "$net" --network-alias keycloak \
    -e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e KC_BOOTSTRAP_ADMIN_PASSWORD="$kc_password" \
    -v "$here/resources/keycloak:/opt/keycloak/data/import:ro" "$keycloak_image" start-dev --import-realm >/dev/null
  "${run[@]}" --network "$net" -e E2E_OIDC_ISSUER=http://keycloak:8080/realms/fleet -e E2E_OIDC_ADMIN_USER=admin \
    -e E2E_OIDC_ADMIN_PASSWORD="$kc_password" "$web_image" \
    robot --outputdir "$out" --console verbose --debugfile debug.log "$@" suites/web.robot suites/web-oidc.robot
  exit
fi
"$runtime" image inspect "$image" >/dev/null 2>&1 || build_image

config=${E2E_CONFIG:-config/$USER.py}
vars=()
if [ -f "$config" ]; then
  config=$(cd "$(dirname "$config")" && pwd)/$(basename "$config")
  vars=(--variablefile /home/e2e/config.py)
elif [ "$suite" != cli ] && [ "$suite" != shell ]; then
  die "no variable file $config. Copy config/example.py to it and fill it in."
fi

mkdir -p ~/.aws results
tty=(-i); [ -t 0 ] && [ -t 1 ] && tty=(-it)
run=("$runtime" run --rm "${tty[@]}" --user "$(id -u):$(id -g)"
  -v "$repo:/work:ro"
  -v "$here/results:/work/tests/e2e/results"
  -v "$HOME/.aws:/home/e2e/.aws"
  -e TERM="${TERM:-xterm}" -e E2E_BIN=/work/tests/e2e/bin -e E2E_FIXTURES=/work/tests/fixtures)
[ ${#vars[@]} -gt 0 ] && run+=(-v "$config:/home/e2e/config.py:ro")
run+=("$image")

if [ -z "$target" ]; then
  exec "${run[@]}" bash
fi
out=results/$suite-$(date -u +%Y%m%dT%H%M%SZ)
mkdir -p "$out"
ln -sfn "$(basename "$out")" results/latest
echo "Report: $out/report.html   Follow it live: tail -f $out/debug.log"
exec "${run[@]}" robot ${vars[@]+"${vars[@]}"} ${extra[@]+"${extra[@]}"} --outputdir "$out" --console verbose \
  --debugfile debug.log "$@" "$target"
