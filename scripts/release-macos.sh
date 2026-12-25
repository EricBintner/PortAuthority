#!/usr/bin/env bash
set -euo pipefail

# Developer ID signing, Apple notarization, and DMG packaging script for Port Authority.
# Usage:
#   DEVELOPER_ID_APP="Developer ID Application: Your Name (TEAMID)" \
#   NOTARY_PROFILE="your-notarytool-profile" \
#   VERSION="0.2.0" \
#   ./scripts/release-macos.sh

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST_DIR="$ROOT_DIR/dist"
APP_DIR="$DIST_DIR/Port Authority.app"
VERSION="${VERSION:-0.2.0}"
DMG_PATH="$DIST_DIR/PortAuthority-${VERSION}-universal.dmg"
ZIP_PATH="$DIST_DIR/PortAuthority-${VERSION}-universal.zip"

if [[ -z "${DEVELOPER_ID_APP:-}" ]]; then
  echo "ERROR: Set DEVELOPER_ID_APP (e.g. 'Developer ID Application: Name (TEAMID)')" >&2
  exit 1
fi
if [[ -z "${NOTARY_PROFILE:-}" ]]; then
  echo "ERROR: Set NOTARY_PROFILE (configured via xcrun notarytool store-credentials)" >&2
  exit 1
fi

echo "==> Building universal app bundle..."
"$ROOT_DIR/scripts/build-macos.sh" --universal

echo "==> Signing nested binary and app bundle with hardened runtime..."
codesign --force --options runtime --timestamp --sign "$DEVELOPER_ID_APP" "$APP_DIR/Contents/MacOS/port-authority"
codesign --force --options runtime --timestamp --sign "$DEVELOPER_ID_APP" "$APP_DIR/Contents/MacOS/PortAuthorityApp"
codesign --force --options runtime --timestamp --sign "$DEVELOPER_ID_APP" "$APP_DIR"
codesign --verify --deep --strict --verbose=2 "$APP_DIR"

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT
APP_NOTARY_ZIP="$WORK_DIR/PortAuthority-notary.zip"
STAGE_DIR="$WORK_DIR/dmg-stage"

echo "==> Notarizing and stapling Port Authority.app first (so Sparkle zip carries its ticket)..."
rm -f "$DMG_PATH" "$ZIP_PATH"
ditto -c -k --keepParent "$APP_DIR" "$APP_NOTARY_ZIP"
xcrun notarytool submit "$APP_NOTARY_ZIP" --keychain-profile "$NOTARY_PROFILE" --wait
xcrun stapler staple "$APP_DIR"
xcrun stapler validate "$APP_DIR"

echo "==> Creating Sparkle zip archive from stapled app bundle..."
ditto -c -k --keepParent "$APP_DIR" "$ZIP_PATH"

echo "==> Creating, signing, notarizing, and stapling DMG installer..."
mkdir -p "$STAGE_DIR"
cp -R "$APP_DIR" "$STAGE_DIR/"
ln -s /Applications "$STAGE_DIR/Applications"
hdiutil create -volname "Port Authority" -srcfolder "$STAGE_DIR" -ov -format UDZO "$DMG_PATH"
codesign --force --timestamp --sign "$DEVELOPER_ID_APP" "$DMG_PATH"
xcrun notarytool submit "$DMG_PATH" --keychain-profile "$NOTARY_PROFILE" --wait
xcrun stapler staple "$DMG_PATH"
xcrun stapler validate "$DMG_PATH"

echo "==> Release artifacts ready:"
echo "    DMG: $DMG_PATH"
echo "    ZIP: $ZIP_PATH"
echo "    Next: run Sparkle 'generate_appcast $DIST_DIR' and publish alongside GitHub Release."
