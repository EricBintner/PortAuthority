# Contributing to Port Authority

Thanks for your interest in contributing. Port Authority is a lightweight localhost port broker and guardrail tool built with Go and a pure native Swift menu-bar app.

## Prerequisites

- **Go 1.26+** (matches `go.mod`)
- **macOS 13+ and Swift 5.10+** (only needed when building or modifying the native menu-bar app in `macos/`)
- **Git**

## Common Local Commands

```sh
make test       # Run Go test suite with race detector (go test -race ./...)
make build      # Build CLI binary to bin/port-authority (with bin/pa symlink)
make mac-app    # Build native macOS bundle to dist/Port Authority.app
make verify-mac # Run vet, race tests, macOS app build, Sparkle/codesign, and zero-WebKit checks locally
make cli-release # Build standalone CLI release archives to dist/ (signs and notarizes the macOS one)
make windows    # Cross-compile Windows binary to dist/pa.exe
make clean      # Remove build outputs (bin/, dist/, macos/.build/)
```

Packaging scripts live under `scripts/`:

- `scripts/build-macos.sh` — Builds the bundled Go CLI and native Swift app (`--universal` for arm64 + x86_64)
- `scripts/release-macos.sh` — Builds, signs, notarizes, and packages a release DMG

## Repository Layout

```text
cmd/port-authority/   Go CLI and daemon entrypoint (port-authority)
internal/             Core packages (api, broker, client, discovery, guard,
                      identity, installer, mcp, model, procstart, runner, store, web)
macos/                Native Swift Package (AppKit NSMenu, zero WebKit)
scripts/              macOS build and release packaging scripts
assets/               SVG brand mark and README banners
docs/                 Design and protocol documentation:
                        ARCHITECTURE.md, HANDSHAKE_PROTOCOL.md,
                        UI_DESIGN.md, ROADMAP.md
.github/              CI workflow and issue/PR templates
```

## Code & Testing Expectations

- Run `go vet ./...` and `go test -race ./...` before opening a PR.
- Keep `macos/` **free of WebKit linkage**—the menu-bar app uses native AppKit `NSMenu` over the Unix domain socket. Run `make verify-mac` on macOS to verify the bundle builds, Sparkle is embedded, the signature passes strict verification, and `otool -L` contains no `WebKit` reference.
- Do **not** add HTTP endpoints that mutate agent configuration files or install MCP/hooks. Installer actions must stay CLI-only with dry-run/manifest support.
- Avoid introducing unnecessary third-party dependencies; keep binaries small and self-contained.
- Update relevant documentation in `docs/` when changing protocol, storage schema, CLI flags, or security behavior.
- Never commit personal workspace paths, tokens, or build artifacts (`bin/`, `dist/`, `macos/.build/`).

## Pull Request Guidelines

- Keep PRs focused on a single logical change or fix.
- Add or update unit tests alongside behavior changes, especially in `internal/guard`, `internal/broker`, `internal/discovery`, `internal/api`, and `internal/installer`.
- Describe how you tested the change (commands run and OS/platform tested).
- For macOS UI changes, verify the app builds via `./scripts/build-macos.sh` and note any visual changes in the PR description.
- See [SECURITY.md](SECURITY.md) if your change touches daemon transport, dashboard auth, or shell-guard behavior.
