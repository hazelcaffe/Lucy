#!/bin/sh
# Builds the static lucy-rt runtime (linux/amd64) inside a golang container.
set -e
cd "$(dirname "$0")"
mkdir -p build
docker volume create lucy-gocache >/dev/null
docker run --rm -u "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod \
  -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=amd64 -e GOFLAGS=-mod=mod \
  -v lucy-gocache:/cache -v "$PWD/runtime:/src" -v "$PWD/build:/out" -w /src golang:1.26-alpine \
  sh -c 'go mod tidy >/dev/null 2>&1 || go mod tidy; go vet ./... && go build -trimpath -ldflags "-s -w" -o /out/lucy-rt .'
ls -la build/lucy-rt
