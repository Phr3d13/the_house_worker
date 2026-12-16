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

mapfile -t go_files < <(find . -type f -name '*.go' -not -path './vendor/*' -print | sort)
if (( ${#go_files[@]} == 0 )); then
  echo "No Go source files found." >&2
  exit 1
fi

format_diff=""
for go_file in "${go_files[@]}"; do
  if ! file_diff="$(gofmt -d "$go_file" 2>&1)"; then
    printf 'gofmt failed for %s:\n%s\n' "$go_file" "$file_diff" >&2
    exit 1
  fi
  if [[ -n "$file_diff" ]]; then
    format_diff+="$file_diff"
echo "== Unit tests =="
go test ./...

echo "== Static analysis =="
go vet ./...

echo "Local checks passed."
\n'
  fi
done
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
