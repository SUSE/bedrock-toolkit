.PHONY: all generate build image test vet lint e2e web-local clean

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

clean:
	rm -rf bin dist internal/lambdacode/assets/bootstrap.zip
