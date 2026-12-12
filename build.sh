#!/bin/sh
set -eu
cd "$(dirname "$0")"
out="${1:-derbent}"
stamp="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
revision="$(git rev-parse --short=12 HEAD 2>/dev/null || true)"
go build -trimpath -ldflags "-X main.buildDate=$stamp -X main.buildRevision=$revision" -o "$out" .
