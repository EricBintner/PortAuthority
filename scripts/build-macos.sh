#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST_DIR="$ROOT_DIR/dist"
APP_DIR="$DIST_DIR/Port Authority.app"
CONTENTS="$APP_DIR/Contents"
MACOS_DIR="$CONTENTS/MacOS"
RESOURCES_DIR="$CONTENTS/Resources"
FRAMEWORKS_DIR="$CONTENTS/Frameworks"
INFO_PLIST_SRC="$ROOT_DIR/macos/Resources/Info.plist"
APP_ICON_SRC="$ROOT_DIR/macos/Resources/AppIcon.icns"
UNIVERSAL=0

if [[ "${1:-}" == "--universal" ]]; then
  UNIVERSAL=1
fi

VERSION="${VERSION:-$(plutil -extract CFBundleShortVersionString raw "$INFO_PLIST_SRC")}"
BUILD_NUMBER="${BUILD_NUMBER:-$(date +%Y%m%d%H%M)}"
SKIP_ADHOC_SIGN="${SKIP_ADHOC_SIGN:-0}"

echo "==> Building Go core binary (port-authority)..."
mkdir -p "$ROOT_DIR/bin" "$DIST_DIR"
rm -f "$ROOT_DIR/bin/port-authority"
if [[ "$UNIVERSAL" -eq 1 ]]; then
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$DIST_DIR/port-authority-arm64" "$ROOT_DIR/cmd/port-authority"
  CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$DIST_DIR/port-authority-amd64" "$ROOT_DIR/cmd/port-authority"
  lipo -create -output "$ROOT_DIR/bin/port-authority" "$DIST_DIR/port-authority-arm64" "$DIST_DIR/port-authority-amd64"
  rm -f "$DIST_DIR/port-authority-arm64" "$DIST_DIR/port-authority-amd64"
else
  HOST_ARCH="$(uname -m)"
  if [[ "$HOST_ARCH" == "arm64" ]]; then
    GO_ARCH="arm64"
  else
    GO_ARCH="amd64"
  fi
  CGO_ENABLED=0 GOOS=darwin GOARCH="$GO_ARCH" go build -trimpath -ldflags="-s -w" -o "$ROOT_DIR/bin/port-authority" "$ROOT_DIR/cmd/port-authority"
fi
ln -sf port-authority "$ROOT_DIR/bin/pa"

echo "==> Building native Swift macOS menu-bar wrapper..."
pushd "$ROOT_DIR/macos" >/dev/null
if [[ "$UNIVERSAL" -eq 1 ]]; then
  swift build -c release --arch arm64 --arch x86_64
  SWIFT_BIN="$(swift build -c release --arch arm64 --arch x86_64 --show-bin-path)/PortAuthorityApp"
else
  swift build -c release
  SWIFT_BIN="$(swift build -c release --show-bin-path)/PortAuthorityApp"
fi
popd >/dev/null

if [[ ! -f "$SWIFT_BIN" ]]; then
  echo "ERROR: Swift binary not found at $SWIFT_BIN" >&2
  exit 1
fi
if [[ ! -f "$APP_ICON_SRC" ]]; then
  echo "ERROR: App icon not found at $APP_ICON_SRC" >&2
  exit 1
fi

echo "==> Assembling $APP_DIR (version $VERSION, build $BUILD_NUMBER)..."
rm -rf "$APP_DIR"
mkdir -p "$MACOS_DIR" "$RESOURCES_DIR" "$FRAMEWORKS_DIR"
cp "$SWIFT_BIN" "$MACOS_DIR/PortAuthorityApp"
cp "$ROOT_DIR/bin/port-authority" "$MACOS_DIR/port-authority"
cp "$INFO_PLIST_SRC" "$CONTENTS/Info.plist"
cp "$APP_ICON_SRC" "$RESOURCES_DIR/AppIcon.icns"
chmod +x "$MACOS_DIR/PortAuthorityApp" "$MACOS_DIR/port-authority"
ln -sf port-authority "$MACOS_DIR/pa"

/usr/libexec/PlistBuddy -c "Set :CFBundleShortVersionString $VERSION" "$CONTENTS/Info.plist"
/usr/libexec/PlistBuddy -c "Set :CFBundleVersion $BUILD_NUMBER" "$CONTENTS/Info.plist"

PACKAGED_VERSION="$(plutil -extract CFBundleShortVersionString raw "$CONTENTS/Info.plist")"
if [[ "$PACKAGED_VERSION" != "$VERSION" ]]; then
  echo "ERROR: packaged CFBundleShortVersionString ($PACKAGED_VERSION) != requested VERSION ($VERSION)" >&2
  exit 1
fi

echo "==> Embedding Sparkle.framework..."
SPARKLE_FRAMEWORK="$(find "$ROOT_DIR/macos/.build" -type d -path "*/macos-arm64_x86_64/Sparkle.framework" -not -path "*/checkouts/*" 2>/dev/null | head -n 1 || true)"
if [[ -z "$SPARKLE_FRAMEWORK" ]]; then
  SPARKLE_FRAMEWORK="$(find "$ROOT_DIR/macos/.build" -type d -name "Sparkle.framework" -not -path "*/checkouts/*" 2>/dev/null | head -n 1 || true)"
fi
if [[ -z "$SPARKLE_FRAMEWORK" || ! -d "$SPARKLE_FRAMEWORK" ]]; then
  echo "ERROR: Sparkle.framework not found in $ROOT_DIR/macos/.build" >&2
  exit 1
fi

# Preserve internal framework symlinks (never use -L)
cp -R "$SPARKLE_FRAMEWORK" "$FRAMEWORKS_DIR/"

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

if [[ ! -f "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/Sparkle" ]]; then
  echo "ERROR: Sparkle binary missing at $BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/Sparkle" >&2
  exit 1
fi

SPARKLE_INSTALL_NAME="@executable_path/../Frameworks/Sparkle.framework/Versions/$SPARKLE_VERSION/Sparkle"
SPARKLE_DEP="$(otool -L "$MACOS_DIR/PortAuthorityApp" | awk '/Sparkle\.framework/ {print $1; exit}')"
if [[ -z "$SPARKLE_DEP" ]]; then
  echo "ERROR: Sparkle framework dependency not found in $MACOS_DIR/PortAuthorityApp load commands" >&2
  exit 1
fi

if [[ "$SPARKLE_DEP" != "$SPARKLE_INSTALL_NAME" ]]; then
  install_name_tool -change "$SPARKLE_DEP" "$SPARKLE_INSTALL_NAME" "$MACOS_DIR/PortAuthorityApp"
fi

if ! otool -l "$MACOS_DIR/PortAuthorityApp" | grep -q "@executable_path/../Frameworks"; then
  install_name_tool -add_rpath "@executable_path/../Frameworks" "$MACOS_DIR/PortAuthorityApp"
fi

echo "==> Verifying load commands..."
if ! otool -L "$MACOS_DIR/PortAuthorityApp" | grep -q "$SPARKLE_INSTALL_NAME"; then
  echo "ERROR: PortAuthorityApp does not reference $SPARKLE_INSTALL_NAME:" >&2
  otool -L "$MACOS_DIR/PortAuthorityApp" >&2
  exit 1
fi
if otool -L "$MACOS_DIR/PortAuthorityApp" | grep -q "WebKit"; then
  echo "ERROR: PortAuthorityApp unexpectedly links against WebKit:" >&2
  otool -L "$MACOS_DIR/PortAuthorityApp" >&2
  exit 1
fi

echo "==> Stripping extended attributes..."
xattr -cr "$APP_DIR"

if [[ "$SKIP_ADHOC_SIGN" != "1" ]]; then
  echo "==> Ad-hoc signing inside-out for local run..."
  for NESTED in \
    "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/XPCServices/Installer.xpc" \
    "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/XPCServices/Downloader.xpc" \
    "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/Autoupdate" \
    "$BUNDLED_SPARKLE/Versions/$SPARKLE_VERSION/Updater.app"; do
    if [[ -e "$NESTED" ]]; then
      codesign --force --sign - "$NESTED"
    fi
  done
  codesign --force --sign - "$BUNDLED_SPARKLE"
  codesign --force --sign - "$MACOS_DIR/port-authority"
  codesign --force --sign - "$MACOS_DIR/PortAuthorityApp"
  codesign --force --sign - "$APP_DIR"
  codesign --verify --deep --strict --verbose=2 "$APP_DIR"
fi

echo "==> Done: $APP_DIR"
