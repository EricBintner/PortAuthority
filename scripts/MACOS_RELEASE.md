# macOS Code Signing, Notarization & Sparkle Auto-Update Guide

Port Authority distributes a signed, notarized universal (`arm64` + `x86_64`) `.dmg` installer with [Sparkle 2](https://sparkle-project.org/) auto-updates.

## One-Time Setup

### 1. Developer ID Application Certificate

Install your `Developer ID Application` certificate in Keychain and confirm it is visible:

```bash
security find-identity -v -p codesigning
```

Example:

```text
1) ... "Developer ID Application: Eric Bintner (FU96NT58N5)"
```

### 2. Apple Notarization Profile

Create an app-specific password at https://account.apple.com (**Sign-In and Security → App-Specific Passwords**), then store it in Keychain:

```bash
xcrun notarytool store-credentials "port-authority-notary" \
  --apple-id "your@email.com" \
  --team-id "FU96NT58N5"
```

Verify readiness without running a build:

```bash
xcrun notarytool history --keychain-profile "port-authority-notary"
```

If Apple returns `403. A required agreement is missing or has expired`, sign in at https://developer.apple.com/account as the account holder and accept the updated agreement before rebuilding.

### 3. Sparkle 2 EdDSA Key Pair

Sparkle stores the Ed25519 private key in your login Keychain under the default `ed25519` account (recommended to share across your apps). Print the public key with:

```bash
$(find macos/.build -type f -name generate_keys -perm +111 | head -n 1) -p
```

The matching public key lives in `macos/Resources/Info.plist` under `SUPublicEDKey`.

### 4. GitHub Pages Appcast Feed

Enable GitHub Pages on `EricBintner/PortAuthority`:

1. **Settings → Pages**
2. Source: **Deploy from a branch**
3. Branch: `main`, folder: `/docs`

Your feed will be served at:

```text
https://ericbintner.github.io/PortAuthority/appcast.xml
```

## Building a Signed, Notarized Release

1. Ensure the Go version in `internal/broker/broker.go` matches `CFBundleShortVersionString` in `macos/Resources/Info.plist` (and `CHANGELOG.md`). `release-macos.sh` enforces parity between `port-authority version` and `CFBundleShortVersionString`.
2. Build, sign inside-out, notarize `.app` first, package/sign/notarize `.dmg`, and EdDSA-sign the final stapled `.dmg`:

```bash
make mac-release
# or with explicit overrides:
VERSION=0.2.0 NOTARY_PROFILE=port-authority-notary ./scripts/release-macos.sh
```

To test packaging locally without notarizing (never publish unnotarized builds):

```bash
NOTARIZE=0 ./scripts/release-macos.sh
```

## Building Standalone CLI Archives

For people who want the CLI, daemon, MCP server and guard without the menu-bar app:

```bash
make cli-release
# or with explicit overrides:
VERSION=0.2.1 NOTARY_PROFILE=port-authority-notary ./scripts/release-cli.sh
```

This writes to `dist/`:

| File | Contents |
| --- | --- |
| `port-authority-vX.Y.Z-darwin-universal.tar.gz` | Universal macOS binary, Developer ID signed with the hardened runtime and notarized. |
| `port-authority-vX.Y.Z-linux-amd64.tar.gz`, `…-linux-arm64.tar.gz` | Static Linux binaries (experimental). |
| `port-authority-vX.Y.Z-checksums.txt` | SHA-256 of the archives, in `shasum -c` format. |

Notes:

- A bare executable cannot be stapled, so there is no `stapler` step; Gatekeeper looks the ticket up online the first time the binary runs.
- The script refuses to continue if `port-authority version` does not match `VERSION`.
- `NOTARIZE=0` skips notarization and `SIGN=0` also skips signing. Both are for local testing only: the archives keep their release names, so delete them from `dist/` afterwards rather than uploading them.

## Publishing a Release

1. Copy the ready-to-paste `<item>` snippet printed at the end of `./scripts/release-macos.sh` into `docs/appcast.xml` (newest release first) and replace `RELEASE_NOTES_HERE`.
2. Validate XML:

```bash
xmllint --noout docs/appcast.xml
```

3. Verify the final artifacts:

```bash
codesign --verify --deep --strict "dist/Port Authority.app"
xcrun stapler validate "dist/Port Authority.app"
xcrun stapler validate "dist/PortAuthority-v0.2.0-universal.dmg"
spctl -a -vv "dist/Port Authority.app"
spctl -a -t open --context context:primary-signature -vv "dist/PortAuthority-v0.2.0-universal.dmg"
```

4. Create a GitHub Release tagged `vX.Y.Z` and upload `dist/PortAuthority-vX.Y.Z-universal.dmg`:

```bash
gh release create v0.2.0 "dist/PortAuthority-v0.2.0-universal.dmg" \
  --title "Port Authority 0.2.0" \
  --notes-file CHANGELOG.md
```

5. Attach the standalone CLI archives and their checksums (the exact command is printed at the end of `./scripts/release-cli.sh`):

```bash
gh release upload v0.2.1 dist/port-authority-v0.2.1-*.tar.gz dist/port-authority-v0.2.1-checksums.txt
```

6. Commit and push the updated `docs/appcast.xml` so GitHub Pages serves the new update.

## Release Checklist (Lessons Learned)

- **Always copy `Sparkle.framework` with `cp -R`** (never `-L`), preserving internal symlinks.
- **Never mask `codesign` failures with `|| true`** — an unsigned nested XPC breaks Gatekeeper.
- **Always run `sign_update` after stapling the DMG** — stapling appends the ticket to the DMG bytes, invalidating earlier EdDSA signatures. If a release asset is ever re-uploaded, regenerate `sparkle:edSignature` and `length` and update `docs/appcast.xml`.
- **Keep `SUFeedURL` and `SUPublicEDKey` valid** — `AppDelegate` refuses to start `SPUStandardUpdaterController` when running outside a `.app` bundle or when either key is missing/placeholder.
- **Build from a clean tag/commit** and verify `CFBundleShortVersionString` matches the release tag before uploading.
- **A local build opening without a Gatekeeper prompt proves nothing** — only `xcrun stapler validate` and `spctl -a -vv` confirm notarization.
