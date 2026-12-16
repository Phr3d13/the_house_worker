#!/usr/bin/env bash
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

bash scripts/check.sh
bash scripts/build-all.sh

VERSION="$(sed -nE 's/^const version = "([^"]+)".*/\1/p' main.go | head -n 1)"
OUT_DIR="$ROOT/dist/house-worker-v$VERSION"
ARCHIVE="$ROOT/dist/house-worker-v$VERSION-all-platforms.tar.gz"

tar -czf "$ARCHIVE" -C "$OUT_DIR" .
if command -v sha256sum >/dev/null 2>&1; then
  (cd "$ROOT/dist" && sha256sum "$(basename "$ARCHIVE")" > "$(basename "$ARCHIVE").sha256")
else
  (cd "$ROOT/dist" && shasum -a 256 "$(basename "$ARCHIVE")" > "$(basename "$ARCHIVE").sha256")
fi

printf '\nLocal release bundle is ready:\n'
printf '  %s\n' "${ARCHIVE#"$ROOT"/}"
printf '  %s\n' "${ARCHIVE#"$ROOT"/}.sha256"
printf '\nNothing was uploaded. Distribute these files using a channel you control.\n'
