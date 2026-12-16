#!/usr/bin/env bash
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

command -v go >/dev/null 2>&1 || {
  echo "Go 1.23+ is required." >&2
  exit 1
}

VERSION="$(sed -nE 's/^const version = "([^"]+)".*/\1/p' main.go | head -n 1)"
if [[ -z "$VERSION" ]]; then
  echo "Could not read the worker version from main.go." >&2
  exit 1
fi

OUT_DIR="$ROOT/dist/house-worker-v$VERSION"
mkdir -p "$OUT_DIR"

targets=(
  "linux amd64"
  "linux arm64"
  "windows amd64"
  "windows arm64"
  "darwin amd64"
  "darwin arm64"
)

for target in "${targets[@]}"; do
  read -r GOOS GOARCH <<< "$target"
  suffix=""
  if [[ "$GOOS" == "windows" ]]; then suffix=".exe"; fi
  output="$OUT_DIR/house-worker-$GOOS-$GOARCH$suffix"

  printf 'Building %s/%s -> %s\n' "$GOOS" "$GOARCH" "${output#"$ROOT"/}"
  CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" \
    go build -trimpath -ldflags="-s -w" -o "$output" .
done

if command -v sha256sum >/dev/null 2>&1; then
  (cd "$OUT_DIR" && sha256sum house-worker-* > SHA256SUMS)
elif command -v shasum >/dev/null 2>&1; then
  (cd "$OUT_DIR" && shasum -a 256 house-worker-* > SHA256SUMS)
else
  echo "Neither sha256sum nor shasum is installed; cannot generate checksums." >&2
  exit 1
fi

printf '\nAll six binaries built successfully.\nArtifacts: %s\n' "${OUT_DIR#"$ROOT"/}"
printf 'Checksums: %s/SHA256SUMS\n' "${OUT_DIR#"$ROOT"/}"
