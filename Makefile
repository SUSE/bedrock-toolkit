.PHONY: all generate build image test vet lint e2e web-local env-setup env-install env-upgrade env-status env-uninstall env-teardown env-up env-down env-test clean

all: generate vet lint test build

# Builds the monthly Lambda zip that bedrock-admin embeds.
generate:
	go generate ./...

build: generate
	mkdir -p bin
	go build -o bin/bedrock-admin ./cmd/bedrock-admin
	go build -o bin/bedrock ./cmd/bedrock
	go build -o bin/bedrock-fleet ./cmd/bedrock-fleet
	go build -o bin/bedrock-fleet-web ./cmd/bedrock-fleet-web

# The fleet web app's container image (deploy/docker/Dockerfile).
image:
	docker build -f deploy/docker/Dockerfile --build-arg VERSION=$$(git describe --tags --always --dirty) \
		--build-arg BUILDPLATFORM=$$(docker version -f '{{.Server.Os}}/{{.Server.Arch}}') -t bedrock-fleet-web .

test: generate
	go test ./...

vet: generate
	go vet ./...

lint: generate
	golangci-lint run ./...

# make e2e SUITE=cli (see tests/e2e/README.md; every suite but cli uses a real AWS account)
e2e:
	tests/e2e/run.sh $(SUITE)

# The web app on localhost against a real report bucket, read-only (scripts/fleet-web-local.sh):
# make web-local PROFILE=infra-dev [PORT=8080] [BUCKET=...] [NOW=2026-12-01T09:00:00Z]
web-local:
	PROFILE=$(PROFILE) PORT=$(PORT) BUCKET=$(BUCKET) NOW=$(NOW) scripts/fleet-web-local.sh

# The life cycle of an environment, with every resource it uses (scripts/fleet-env.sh):
# make env-up ENV=dev PROFILE=infra-dev                         a local kind cluster
# make env-upgrade ENV=staging ENV_FILE=~/fleet/staging.env VERSION=v1.2.3
# make env-teardown ENV=prod ENV_FILE=~/fleet/prod.env CONFIRM=bedrock-fleet-web-prod
# Phases: env-setup, env-install, env-upgrade, env-status, env-uninstall, env-teardown; env-up
# (setup, then install or upgrade) and env-down (teardown). DRY_RUN=1 prints the commands that
# change something instead of running them.
ENV_TARGETS := env-setup env-install env-upgrade env-status env-uninstall env-teardown env-up env-down
$(ENV_TARGETS):
	PROFILE=$(PROFILE) ENV_FILE=$(ENV_FILE) VERSION=$(VERSION) PULL=$(PULL) CONFIRM=$(CONFIRM) PORT=$(PORT) \
		RESTORE=$(RESTORE) PURGE=$(PURGE) SNAPSHOT=$(SNAPSHOT) FORCE=$(FORCE) STAGING_ENV_FILE=$(STAGING_ENV_FILE) \
		DRY_RUN=$(DRY_RUN) scripts/fleet-env.sh $(subst env-,,$@) $(ENV)

# The script's tests, with a fake aws (no AWS calls).
env-test:
	scripts/fleet-env_test.sh

clean:
	rm -rf bin dist internal/lambdacode/assets/bootstrap.zip
