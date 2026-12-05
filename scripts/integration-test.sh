#!/usr/bin/env bash
# Runs the Go integration tests against a running stack (docker compose up -d).
# Set SVG_CAP_ACTIVE=1 for a stack started with SVG_MAX_SVG_BYTES lowered:
#   SVG_MAX_SVG_BYTES=1048576 docker compose up -d --wait cpp-engine
#   SVG_CAP_ACTIVE=1 bash scripts/integration-test.sh
set -euo pipefail
cd "$(dirname "$0")/../api"
docker run --rm --network host -v "$PWD":/w -v svg-go-cache:/go -w /w \
  -e API_URL="${API_URL:-http://localhost:8080}" \
  -e ENGINE_ADDR="${ENGINE_ADDR:-localhost:50051}" \
  -e SVG_CAP_ACTIVE="${SVG_CAP_ACTIVE:-}" golang:1.24-bookworm \
  go test -tags integration -count=1 -v ./test/integration
