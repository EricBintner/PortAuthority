#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST_DIR="$ROOT_DIR/dist"
APP_DIR="$DIST_DIR/Port Authority.app"
CONTENTS="$APP_DIR/Contents"
MACOS_DIR="$CONTENTS/MacOS"
RESOURCES_DIR="$CONTENTS/Resources"
UNIVERSAL=0

if [[ "${1:-}" == "--universal" ]]; then
  UNIVERSAL=1
fi

echo "==> Building Go core binary (port-authority)..."
mkdir -p "$ROOT_DIR/bin" "$DIST_DIR"
if [[ "$UNIVERSAL" -eq 1 ]]; then
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags="-s -w" -o "$DIST_DIR/port-authority-arm64" "$ROOT_DIR/cmd/port-authority"
  CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags="-s -w" -o "$DIST_DIR/port-authority-amd64" "$ROOT_DIR/cmd/port-authority"
  lipo -create -output "$ROOT_DIR/bin/port-authority" "$DIST_DIR/port-authority-arm64" "$DIST_DIR/port-authority-amd64"
  rm -f "$DIST_DIR/port-authority-arm64" "$DIST_DIR/port-authority-amd64"
else
  HOST_ARCH="$(uname -m)"
  if [[ "$HOST_ARCH" == "arm64" ]]; then
    GO_ARCH="arm64"
  else
    GO_ARCH="amd64"
  fi
  CGO_ENABLED=0 GOOS=darwin GOARCH="$GO_ARCH" go build -ldflags="-s -w" -o "$ROOT_DIR/bin/port-authority" "$ROOT_DIR/cmd/port-authority"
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

echo "==> Assembling $APP_DIR..."
rm -rf "$APP_DIR"
mkdir -p "$MACOS_DIR" "$RESOURCES_DIR"
cp "$SWIFT_BIN" "$MACOS_DIR/PortAuthorityApp"
cp "$ROOT_DIR/bin/port-authority" "$MACOS_DIR/port-authority"
cp "$ROOT_DIR/macos/Resources/Info.plist" "$CONTENTS/Info.plist"
chmod +x "$MACOS_DIR/PortAuthorityApp" "$MACOS_DIR/port-authority"
ln -sf port-authority "$MACOS_DIR/pa"

echo "==> Ad-hoc signing for local run..."
codesign --force --deep --sign - "$APP_DIR"
codesign --verify --verbose=2 "$APP_DIR"

echo "==> Done: $APP_DIR"
