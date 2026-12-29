# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Standalone CLI archives:** `make cli-release` (`scripts/release-cli.sh`) builds `port-authority` archives for macOS (universal, Developer ID signed and notarized) and Linux (`amd64`, `arm64`, experimental) with a SHA-256 checksums file, for installs without the menu-bar app.

### Changed

- Release builds of the Go binary now use `-trimpath`, so published binaries no longer embed the build machine's source and module cache paths.

## [0.2.1] - 2026-12-27

### Fixed

- `stop` no longer signals a process behind a `managed_runs` row that has no recorded start time (rows carried over from a v0.1 database); such rows are purged without signalling.
- A failed process lookup (for example `ps` timing out under load) no longer deletes a live `run` registration; the row is kept and nothing is signalled until identity can be verified.
- Windows now verifies run identity with the real process creation time instead of a PID-derived placeholder.
- Slots that v0.1 placed on a now-denied port (such as browser-blocked `4190`) move to a free port inside the same block on the next claim; pinned slots are left alone.
- The store refuses to open a database whose schema is newer than the binary, before creating or altering any table.

## [0.2.0] - 2026-12-25

### Added

- **Pure native Swift `NSMenu` menu-bar app:** Rebuilt the macOS companion app on AppKit `NSMenu` over the Unix domain socket with zero `WebKit` linkage, custom live-slot rows with hover actions, aligned port badges, grouped Services sections, and improved light-mode contrast for drifted ports and conflict headers.
- **UDS-first daemon transport:** The daemon now listens on a mode-`0600` Unix domain socket (`daemon.sock`) inside a mode-`0700` data directory, binding **zero TCP ports at rest** on Unix.
- **Opt-in web dashboard:** Added lazy ephemeral loopback TCP enablement via `port-authority open` (or `port-authority daemon --web`) protected by a per-launch mode-`0600` `dashboard.token`, `HttpOnly; SameSite=Strict` session cookie (`pa_session`), loopback `Host`/`Origin`/`Sec-Fetch-Site` checks, and strict JSON content-type validation.
- **Compact 2-tool MCP server:** Streamlined MCP exposure to `claim_ports` and `stop_ports` with concise single-line JSON payloads.
- **Observe-without-lease grouping:** Discovery now groups observed running dev servers by repo/worktree and monorepo service name without creating synthetic leases, and reduces false split-bind detection.
- **Semantic shell parser guard:** Upgraded `guard check` with a semantic shell parser to accurately detect unsafe port/PID kills across chained commands, subshells, and wrappers.
- **Framework flag injection in `port-authority run`:** Automatically injects the assigned port flag/env conventions for common dev frameworks when launching commands.
- **Manifest-backed Claude Code installer:** Added `port-authority install claude` (with `--dry-run` and `uninstall claude`) using surgical JSON diffs and a reversible manifest without any HTTP install endpoints.
- **SQLite schema v2:** Migrated persistent state to `PRAGMA user_version = 2` with automatic upgrade from v0.1 databases, process start-time identity checks (`procstart`), and identity bounds.
- **82-block denylist:** Expanded well-known port exclusions across `4100–4999`, reserving 82 clean 10-port blocks.
- **Repository organization & open-source scaffolding:** Moved CLI entrypoint to `cmd/port-authority` and macOS packaging scripts to `scripts/build-macos.sh` and `scripts/release-macos.sh`, and added `LICENSE`, `SECURITY.md`, `CONTRIBUTING.md`, `CHANGELOG.md`, CI workflow, and GitHub templates.

### Changed

- Widened live-port scan timeout to 8s in `watchBoundPort` and switched `SessionStart` hooks to cached state for faster, non-blocking startup.
- Enforced staggered watcher scheduling, claim deduplication, and ownership-verified stop checks before terminating observed processes.
- Updated macOS app shutdown handling to use clean `SIGTERM` delivery.
- Removed `WebKit` dependency and embedded popover webview from `macos/`.

### Fixed

- Eliminated false split-bind warnings on dual-stack/multi-socket dev servers.
- Improved light-mode text contrast for drifted ports and conflict headers in the native menu.

## [0.1.0] - 2026-12-24

### Added

- Initial release of Port Authority: Go daemon, SQLite store, OS port/process discovery, shell kill guardrails, MCP server, and CLI.
- Persistent project/worktree port-block allocation in `4100–4999`.
- Embedded project-grouped web dashboard with live Server-Sent Events (SSE).
- Native Swift macOS menu-bar app, app bundle build script, and DMG signing/notarization release pipeline.
- Core local API hardening (loopback checks, CSRF/origin validation, claim concurrency safety, PGID-aware stops, guard pattern handling).
- Noise filtering to exclude desktop, IDE, and agent IPC sockets from unmanaged port lists.
- Initial architecture, handshake protocol, UI design, and roadmap documentation under `docs/`.

[0.2.1]: https://github.com/EricBintner/PortAuthority/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/EricBintner/PortAuthority/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/EricBintner/PortAuthority/releases/tag/v0.1.0
