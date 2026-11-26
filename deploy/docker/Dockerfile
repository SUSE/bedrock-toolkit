# The fleet web app (bedrock-fleet-web). Build from the repository root:
#   docker build -f deploy/docker/Dockerfile -t bedrock-fleet-web .
# Go cross-compiles on the build machine's platform, so a multi-platform build needs no emulation:
#   docker buildx build --platform linux/amd64,linux/arm64 -f deploy/docker/Dockerfile .
# The legacy builder (DOCKER_BUILDKIT=0, or no buildx) doesn't set BUILDPLATFORM: make image passes it.
ARG GO_VERSION=1.27
ARG BUILDPLATFORM
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/bedrock-fleet-web ./cmd/bedrock-fleet-web

# Static, no shell, runs as uid 65532. SQLite (sqlite:/data/fleet.db) needs a writable volume at /data.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/bedrock-fleet-web /bedrock-fleet-web
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/bedrock-fleet-web"]
CMD ["serve"]
