# The fleet web app (bedrock-fleet). Build from the repository root:
#   docker build -f deploy/docker/Dockerfile -t bedrock-fleet .
ARG GO_VERSION=1.27
FROM golang:${GO_VERSION} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/bedrock-fleet ./cmd/bedrock-fleet

# Static, no shell, runs as uid 65532. SQLite (sqlite:/data/fleet.db) needs a writable volume at /data.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/bedrock-fleet /bedrock-fleet
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/bedrock-fleet"]
CMD ["serve"]
