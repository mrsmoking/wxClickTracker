# syntax=docker/dockerfile:1.7
# One Dockerfile for both binaries: docker build --build-arg SERVICE=tracker|ingester .

ARG GO_VERSION=1.27

FROM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG SERVICE
ARG VERSION=dev
RUN test -n "$SERVICE" || (echo "SERVICE build arg is required" && exit 1)
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -ldflags="-s -w -X main.version=${VERSION}" -o /out/app ./cmd/${SERVICE}
# Writable spool directory owned by the distroless nonroot user (65532).
RUN mkdir -p /out/spool

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
COPY --from=build --chown=65532:65532 /out/spool /var/lib/tracker/spool
USER 65532:65532
ENTRYPOINT ["/app"]
