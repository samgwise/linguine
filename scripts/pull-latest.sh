#!/usr/bin/env bash
# Fetch the newest green build of main from the rolling "latest" GitHub
# release and stage it locally.
#
# Usage: ./pull-latest.sh [PLATFORM] [target-dir]
#
# PLATFORM is os-arch (linux-amd64, linux-arm64, darwin-amd64,
# darwin-arm64, windows-amd64, windows-arm64); a bare arch (amd64, arm64)
# keeps meaning linux, matching the script's original documented
# interface.
#
# This script deliberately does NOT restart or manage any services — picking
# up a new build (e.g. systemctl restart linguine) is the server's own
# configuration/stack responsibility. A paired deploy.sh (pull, swap,
# restart, roll back) and an autoupdate.sh (poll-and-deploy-on-change) that
# build on this are described in the README's "Automatic self-deployment"
# section.
set -euo pipefail

REPO="samgwise/linguine"
PLATFORM="${1:-amd64}"
TARGET="${2:-.}"
case "$PLATFORM" in
  amd64)        OS="linux";  ARCH="amd64" ;;
  arm64)        OS="linux";  ARCH="arm64" ;;
  linux-amd64)  OS="linux";  ARCH="amd64" ;;
  linux-arm64)  OS="linux";  ARCH="arm64" ;;
  darwin-amd64)  OS="darwin";  ARCH="amd64" ;;
  darwin-arm64)  OS="darwin";  ARCH="arm64" ;;
  windows-amd64) OS="windows"; ARCH="amd64" ;;
  windows-arm64) OS="windows"; ARCH="arm64" ;;
  *) echo "error: unsupported platform '$PLATFORM' (use linux-amd64, linux-arm64, darwin-amd64, darwin-arm64, windows-amd64, windows-arm64, or a bare amd64/arm64 for linux)" >&2; exit 2 ;;
esac

BASE="https://github.com/${REPO}/releases/latest/download"
TARBALL="linguine-${OS}-${ARCH}.tar.gz"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT

# The publish job briefly deletes the "latest" release before recreating it,
# so a 404 can be transient — retry a few times before giving up.
fetch() {
  local url="$1" out="$2" attempt
  for attempt in 1 2 3 4 5; do
    if curl -fsSL --retry 2 -o "$out" "$url"; then
      return 0
    fi
    echo "fetch failed (attempt $attempt/5), retrying in 10s..." >&2
    sleep 10
  done
  echo "error: could not download $url" >&2
  return 1
}

echo "Fetching ${TARBALL} from ${REPO} (rolling latest)..."
fetch "${BASE}/${TARBALL}" "${STAGE}/${TARBALL}"
fetch "${BASE}/${TARBALL}.sha256" "${STAGE}/${TARBALL}.sha256"

echo "Verifying checksum..."
(cd "$STAGE" && sha256sum -c "${TARBALL}.sha256")

echo "Extracting to ${TARGET}..."
tar -xzf "${STAGE}/${TARBALL}" -C "$TARGET"

echo
echo "Staged binaries in ${TARGET}:"
# Windows builds carry an .exe suffix, and the version probe can only run
# when the staged platform matches this host — either way it is advisory.
BIN="./linguine"
[ "$OS" = "windows" ] && BIN="./linguine.exe"
( cd "$TARGET" && echo "  linguine $($BIN version 2>/dev/null || echo '(version check skipped: not runnable here)')" )
echo
echo "Done. Restart the service (systemd unit / deploy stack) to pick up the new build."
