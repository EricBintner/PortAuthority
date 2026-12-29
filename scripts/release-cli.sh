#!/usr/bin/env bash
set -euo pipefail

# Standalone `port-authority` CLI archives for GitHub Releases, for people who
# want the CLI, daemon, MCP server and guard without the macOS menu-bar app.
#
# Produces in dist/:
#   port-authority-v<VERSION>-darwin-universal.tar.gz   Developer ID signed + notarized
#   port-authority-v<VERSION>-linux-amd64.tar.gz
#   port-authority-v<VERSION>-linux-arm64.tar.gz
#   port-authority-v<VERSION>-checksums.txt             SHA-256 of the archives above
#
# Usage:
#   ./scripts/release-cli.sh
#
# Environment overrides:
#   DEVELOPER_ID_APP  Developer ID Application signing identity
#   NOTARY_PROFILE    xcrun notarytool keychain profile (default: port-authority-notary)
#   VERSION           Release version string (default: CFBundleShortVersionString in Info.plist)
#   NOTARIZE          Set to 0 to skip notarization (local testing only, never publish)
#   SIGN              Set to 0 to also skip Developer ID signing (local testing only, never publish)

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST_DIR="$ROOT_DIR/dist"
INFO_PLIST_SRC="$ROOT_DIR/macos/Resources/Info.plist"

DEVELOPER_ID_APP="${DEVELOPER_ID_APP:-Developer ID Application: Eric Bintner (FU96NT58N5)}"
NOTARY_PROFILE="${NOTARY_PROFILE:-port-authority-notary}"
VERSION="${VERSION:-$(plutil -extract CFBundleShortVersionString raw "$INFO_PLIST_SRC")}"
NOTARIZE="${NOTARIZE:-1}"
SIGN="${SIGN:-1}"
if [[ "$SIGN" == "0" ]]; then
  NOTARIZE=0
fi

PREFIX="port-authority-v${VERSION}"
CHECKSUMS="$DIST_DIR/${PREFIX}-checksums.txt"
LDFLAGS="-s -w"

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT
mkdir -p "$DIST_DIR"

build() { # build <goos> <goarch> <output>
  CGO_ENABLED=0 GOOS="$1" GOARCH="$2" go build -trimpath -ldflags="$LDFLAGS" -o "$3" "$ROOT_DIR/cmd/port-authority"
}

package() { # package <binary> <archive-name>
  local stage="$WORK_DIR/stage-$2"
  mkdir -p "$stage"
  cp "$1" "$stage/port-authority"
  chmod 755 "$stage/port-authority"
  cp "$ROOT_DIR/LICENSE" "$stage/LICENSE"
  # COPYFILE_DISABLE keeps macOS tar from adding AppleDouble (._*) entries;
  # the owner flags keep the builder's user name and ids out of the archive.
  COPYFILE_DISABLE=1 tar -czf "$DIST_DIR/$2" --uid 0 --gid 0 --numeric-owner -C "$stage" port-authority LICENSE
  echo "    $DIST_DIR/$2"
}

ARCHIVES=()

echo "==> Building macOS universal CLI (v$VERSION)..."
build darwin arm64 "$WORK_DIR/port-authority-darwin-arm64"
build darwin amd64 "$WORK_DIR/port-authority-darwin-amd64"
DARWIN_BIN="$WORK_DIR/port-authority"
lipo -create -output "$DARWIN_BIN" "$WORK_DIR/port-authority-darwin-arm64" "$WORK_DIR/port-authority-darwin-amd64"

VERSION_OUT="$("$DARWIN_BIN" version)"
if [[ "$VERSION_OUT" != "port-authority $VERSION" ]]; then
  echo "ERROR: CLI reports '$VERSION_OUT', expected 'port-authority $VERSION'." >&2
  echo "       Bump Version in internal/broker/broker.go to match Info.plist." >&2
  exit 1
fi

if [[ "$SIGN" != "0" ]]; then
  echo "==> Signing macOS CLI with Developer ID ($DEVELOPER_ID_APP)..."
  codesign --force --options runtime --timestamp --sign "$DEVELOPER_ID_APP" "$DARWIN_BIN"
  codesign --verify --strict --verbose=2 "$DARWIN_BIN"
fi

if [[ "$NOTARIZE" != "0" ]]; then
  echo "==> Checking notarization profile '$NOTARY_PROFILE'..."
  if ! NOTARY_CHECK="$(xcrun notarytool history --keychain-profile "$NOTARY_PROFILE" 2>&1)"; then
    echo "ERROR: Apple's notary service refused the request — refusing to publish unnotarized build." >&2
    echo "$NOTARY_CHECK" | head -n 5 | sed 's/^/         /' >&2
    echo "       Configure credentials with: xcrun notarytool store-credentials \"$NOTARY_PROFILE\"" >&2
    echo "       For local testing only, re-run with NOTARIZE=0." >&2
    exit 1
  fi

  # A bare executable cannot be stapled; Gatekeeper checks its ticket online on first run.
  echo "==> Notarizing macOS CLI (2-5 min)..."
  ditto -c -k "$DARWIN_BIN" "$WORK_DIR/port-authority-notary.zip"
  if ! xcrun notarytool submit "$WORK_DIR/port-authority-notary.zip" --keychain-profile "$NOTARY_PROFILE" --wait; then
    echo "ERROR: CLI notarization failed. Inspect with: xcrun notarytool log <id> --keychain-profile \"$NOTARY_PROFILE\"" >&2
    exit 1
  fi
fi

echo "==> Packaging archives..."
package "$DARWIN_BIN" "${PREFIX}-darwin-universal.tar.gz"
ARCHIVES+=("${PREFIX}-darwin-universal.tar.gz")

for ARCH in amd64 arm64; do
  build linux "$ARCH" "$WORK_DIR/port-authority-linux-$ARCH"
  package "$WORK_DIR/port-authority-linux-$ARCH" "${PREFIX}-linux-${ARCH}.tar.gz"
  ARCHIVES+=("${PREFIX}-linux-${ARCH}.tar.gz")
done

echo "==> Writing checksums ($CHECKSUMS)..."
(cd "$DIST_DIR" && shasum -a 256 "${ARCHIVES[@]}") > "$CHECKSUMS"
(cd "$DIST_DIR" && shasum -a 256 -c "$(basename "$CHECKSUMS")")

echo ""
if [[ "$NOTARIZE" == "0" ]]; then
  echo "WARNING: built with SIGN=$SIGN NOTARIZE=0. The macOS archive is for local testing only — do not publish it."
else
  echo "==> CLI archives ready. Attach them to the release:"
  echo "    gh release upload v$VERSION \\"
  for A in "${ARCHIVES[@]}"; do
    echo "      \"dist/$A\" \\"
  done
  echo "      \"dist/$(basename "$CHECKSUMS")\""
fi
