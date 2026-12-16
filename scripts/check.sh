#!/usr/bin/env bash
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

if ! command -v go >/dev/null 2>&1; then
  echo "Go 1.23+ is required. Install Go locally, then rerun this command." >&2
  exit 1
fi

go_version="$(go env GOVERSION)"
if [[ ! "$go_version" =~ ^go([0-9]+)\.([0-9]+) ]]; then
  echo "Could not parse Go version: $go_version" >&2
  exit 1
fi
go_major="${BASH_REMATCH[1]}"
go_minor="${BASH_REMATCH[2]}"
if (( go_major < 1 || (go_major == 1 && go_minor < 23) )); then
  echo "Go 1.23 or newer is required; found $go_version." >&2
  exit 1
fi

go_files="$(find . -type f -name '*.go' -not -path './vendor/*' -print | sort)"
if [[ -z "$go_files" ]]; then
  echo "No Go source files found." >&2
  exit 1
fi

format_diff="$(printf '%s\\n' "$go_files" | xargs gofmt -d)"
if [[ -n "$format_diff" ]]; then
  printf '%s\n' "$format_diff" >&2
  echo "Go source is not gofmt-clean. Run: make format" >&2
  exit 1
fi

echo "== Unit tests =="
go test ./...

echo "== Static analysis =="
go vet ./...

echo "Local checks passed."
