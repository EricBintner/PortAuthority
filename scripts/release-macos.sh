#!/usr/bin/env bash
set -euo pipefail

# Developer ID signing, Apple notarization, DMG packaging, and Sparkle EdDSA signing
# for Port Authority.
#
# Usage:
#   ./scripts/release-macos.sh
#
# Environment overrides:
#   DEVELOPER_ID_APP  Developer ID Application signing identity
#   NOTARY_PROFILE    xcrun notarytool keychain profile (default: PowerMate-Notarization2)
#   VERSION           Release version string (default: CFBundleShortVersionString in Info.plist)
#   BUILD_NUMBER      Numeric Sparkle/CFBundleVersion (default: YYYYMMDDHHMM)
#   NOTARIZE          Set to 0 to skip notarization (local testing only, never publish)

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST_DIR="$ROOT_DIR/dist"
APP_DIR="$DIST_DIR/Port Authority.app"
CONTENTS="$APP_DIR/Contents"
MACOS_DIR="$CONTENTS/MacOS"
FRAMEWORKS_DIR="$CONTENTS/Frameworks"
INFO_PLIST_SRC="$ROOT_DIR/macos/Resources/Info.plist"
ENTITLEMENTS="$ROOT_DIR/macos/Resources/PortAuthorityApp.entitlements"

DEVELOPER_ID_APP="${DEVELOPER_ID_APP:-Developer ID Application: Eric Bintner (FU96NT58N5)}"
NOTARY_PROFILE="${NOTARY_PROFILE:-PowerMate-Notarization2}"
VERSION="${VERSION:-$(plutil -extract CFBundleShortVersionString raw "$INFO_PLIST_SRC")}"
BUILD_NUMBER="${BUILD_NUMBER:-$(date +%Y%m%d%H%M)}"
NOTARIZE="${NOTARIZE:-1}"
DMG_NAME="PortAuthority-v${VERSION}-universal.dmg"
DMG_PATH="$DIST_DIR/$DMG_NAME"

if [[ ! -f "$ENTITLEMENTS" ]]; then
  echo "ERROR: Entitlements file not found at $ENTITLEMENTS" >&2
  exit 1
fi

echo "==> Building universal app bundle (v$VERSION, build $BUILD_NUMBER)..."
SKIP_ADHOC_SIGN=1 VERSION="$VERSION" BUILD_NUMBER="$BUILD_NUMBER" "$ROOT_DIR/scripts/build-macos.sh" --universal

echo "==> Running pre-sign release guards..."
GO_VERSION_OUT="$("$MACOS_DIR/port-authority" version)"
if [[ "$GO_VERSION_OUT" != "port-authority $VERSION" ]]; then
  echo "ERROR: Bundled Go binary reports '$GO_VERSION_OUT', expected 'port-authority $VERSION'" >&2
  exit 1
fi

PACKAGED_VERSION="$(plutil -extract CFBundleShortVersionString raw "$CONTENTS/Info.plist")"
if [[ "$PACKAGED_VERSION" != "$VERSION" ]]; then
  echo "ERROR: Packaged CFBundleShortVersionString ($PACKAGED_VERSION) != requested VERSION ($VERSION)" >&2
  exit 1
fi

FEED_URL="$(plutil -extract SUFeedURL raw "$CONTENTS/Info.plist")"
if [[ "$FEED_URL" != https://* ]]; then
  echo "ERROR: SUFeedURL must start with https:// (got '$FEED_URL')" >&2
  exit 1
fi

ED_KEY="$(plutil -extract SUPublicEDKey raw "$CONTENTS/Info.plist")"
ED_KEY_UPPER="$(printf '%s' "$ED_KEY" | tr '[:lower:]' '[:upper:]')"
if [[ "${#ED_KEY}" -ne 44 || "$ED_KEY" != *= || "$ED_KEY_UPPER" == *REPLACE_WITH* ]]; then
  echo "ERROR: SUPublicEDKey is missing, malformed, or placeholder (got '$ED_KEY')" >&2
  exit 1
fi

BUNDLED_SPARKLE="$FRAMEWORKS_DIR/Sparkle.framework"
if [[ -L "$BUNDLED_SPARKLE/Versions/Current" ]]; then
  SPARKLE_VERSION="$(readlink "$BUNDLED_SPARKLE/Versions/Current")"
else
  SPARKLE_BINARY="$(find "$BUNDLED_SPARKLE/Versions" -type f -name Sparkle -print -quit 2>/dev/null || true)"
  if [[ -z "$SPARKLE_BINARY" ]]; then
    echo "ERROR: Sparkle binary not found inside bundled framework" >&2
    exit 1
  fi
  SPARKLE_VERSION="$(basename "$(dirname "$SPARKLE_BINARY")")"
fi

for BIN in \
  "$MACOS_DIR/PortAuthorityApp" \
  "$MACOS_DIR/port-authority" \
  "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/Sparkle"; do
  ARCHS="$(lipo -info "$BIN")"
  echo "    $ARCHS"
  if [[ "$ARCHS" != *arm64* || "$ARCHS" != *x86_64* ]]; then
    echo "ERROR: Expected universal (arm64 + x86_64) binary: $BIN" >&2
    exit 1
  fi
done

echo "==> Stripping extended attributes..."
xattr -cr "$APP_DIR"

echo "==> Signing inside-out with Developer ID ($DEVELOPER_ID_APP)..."
for NESTED in \
  "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/XPCServices/Installer.xpc" \
  "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/XPCServices/Downloader.xpc" \
  "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/Autoupdate" \
  "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/Updater.app"; do
  if [[ -e "$NESTED" ]]; then
    codesign --force --options runtime --timestamp --sign "$DEVELOPER_ID_APP" "$NESTED"
  fi
done
codesign --force --options runtime --timestamp --sign "$DEVELOPER_ID_APP" "$BUNDLED_SPARKLE"
codesign --force --options runtime --timestamp --sign "$DEVELOPER_ID_APP" "$MACOS_DIR/port-authority"
codesign --force --options runtime --timestamp --entitlements "$ENTITLEMENTS" --sign "$DEVELOPER_ID_APP" "$MACOS_DIR/PortAuthorityApp"
codesign --force --options runtime --timestamp --entitlements "$ENTITLEMENTS" --sign "$DEVELOPER_ID_APP" "$APP_DIR"

echo "==> Verifying app signature..."
codesign --verify --deep --strict --verbose=2 "$APP_DIR"
codesign -dv --verbose=2 "$APP_DIR" 2>&1 | grep -E "(Authority|TeamIdentifier|Signature|flags)" || true

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT
APP_NOTARY_ZIP="$WORK_DIR/PortAuthority-app-notary.zip"
STAGE_DIR="$WORK_DIR/dmg-stage"

if [[ "$NOTARIZE" != "0" ]]; then
  echo "==> Checking notarization profile '$NOTARY_PROFILE'..."
  if ! NOTARY_CHECK="$(xcrun notarytool history --keychain-profile "$NOTARY_PROFILE" 2>&1)"; then
    echo "ERROR: Apple's notary service refused the request — refusing to publish unnotarized build." >&2
    echo "       Apple's answer (profile '$NOTARY_PROFILE'):" >&2
    echo "$NOTARY_CHECK" | head -n 5 | sed 's/^/         /' >&2
    if grep -qi "agreement" <<<"$NOTARY_CHECK"; then
      echo "       Accept the pending agreement at https://developer.apple.com/account as the account holder." >&2
    else
      echo "       Configure credentials with: xcrun notarytool store-credentials \"$NOTARY_PROFILE\"" >&2
    fi
    echo "       For local testing only, re-run with NOTARIZE=0." >&2
    exit 1
  fi

  echo "==> Notarizing and stapling Port Authority.app first (2-5 min)..."
  ditto -c -k --keepParent "$APP_DIR" "$APP_NOTARY_ZIP"
  if ! xcrun notarytool submit "$APP_NOTARY_ZIP" --keychain-profile "$NOTARY_PROFILE" --wait; then
    echo "ERROR: App notarization failed. Inspect with: xcrun notarytool log <id> --keychain-profile \"$NOTARY_PROFILE\"" >&2
    exit 1
  fi
  xcrun stapler staple "$APP_DIR"
  xcrun stapler validate "$APP_DIR"
  spctl -a -vv "$APP_DIR"
fi

echo "==> Creating DMG installer ($DMG_PATH)..."
rm -f "$DMG_PATH"
mkdir -p "$STAGE_DIR"
cp -R "$APP_DIR" "$STAGE_DIR/"
ln -s /Applications "$STAGE_DIR/Applications"
hdiutil create -volname "Port Authority" -srcfolder "$STAGE_DIR" -ov -format UDZO "$DMG_PATH"

echo "==> Signing DMG..."
codesign --force --timestamp --sign "$DEVELOPER_ID_APP" "$DMG_PATH"

if [[ "$NOTARIZE" != "0" ]]; then
  echo "==> Notarizing and stapling DMG (2-5 min)..."
  if ! xcrun notarytool submit "$DMG_PATH" --keychain-profile "$NOTARY_PROFILE" --wait; then
    echo "ERROR: DMG notarization failed. Inspect with: xcrun notarytool log <id> --keychain-profile \"$NOTARY_PROFILE\"" >&2
    exit 1
  fi
  xcrun stapler staple "$DMG_PATH"
  xcrun stapler validate "$DMG_PATH"
  spctl -a -t open --context context:primary-signature -vv "$DMG_PATH"
fi

DMG_SIZE="$(du -h "$DMG_PATH" | cut -f1 | tr -d ' ')"
DMG_BYTES="$(wc -c < "$DMG_PATH" | tr -d ' ')"
PUB_DATE="$(date -R)"

echo "==> Signing final DMG with Sparkle EdDSA (post-stapling)..."
SIGN_UPDATE="$(find "$ROOT_DIR/macos/.build" -type f -name "sign_update" -perm +111 2>/dev/null | head -n 1 || true)"
if [[ -z "$SIGN_UPDATE" || ! -x "$SIGN_UPDATE" ]]; then
  echo "ERROR: Sparkle sign_update tool not found under $ROOT_DIR/macos/.build" >&2
  exit 1
fi

SIGN_OUT="$("$SIGN_UPDATE" "$DMG_PATH")"
echo "    $SIGN_OUT"
ED_SIG="$(printf '%s' "$SIGN_OUT" | sed -n 's/.*sparkle:edSignature="\([^"]*\)".*/\1/p')"
if [[ -z "$ED_SIG" ]]; then
  echo "ERROR: Could not parse sparkle:edSignature from sign_update output" >&2
  exit 1
fi
"$SIGN_UPDATE" --verify "$DMG_PATH" "$ED_SIG"

echo ""
echo "==> Release artifacts ready:"
echo "    App:     $APP_DIR"
echo "    DMG:     $DMG_PATH ($DMG_SIZE / $DMG_BYTES bytes)"
echo "    Version: $VERSION ($BUILD_NUMBER)"
echo ""
echo "==> Appcast <item> snippet for docs/appcast.xml:"
cat <<XML
    <item>
      <title>Version ${VERSION}</title>
      <description><![CDATA[
        <h2>Port Authority ${VERSION}</h2>
        <ul>
          <li>RELEASE_NOTES_HERE</li>
        </ul>
      ]]></description>
      <pubDate>${PUB_DATE}</pubDate>
      <sparkle:version>${BUILD_NUMBER}</sparkle:version>
      <sparkle:shortVersionString>${VERSION}</sparkle:shortVersionString>
      <sparkle:minimumSystemVersion>13.0</sparkle:minimumSystemVersion>
      <enclosure
        url="https://github.com/EricBintner/PortAuthority/releases/download/v${VERSION}/${DMG_NAME}"
        length="${DMG_BYTES}"
        type="application/octet-stream"
        sparkle:edSignature="${ED_SIG}"
      />
    </item>
XML
