# Implementation Roadmap

This roadmap keeps scope disciplined: each phase produces a usable tool on its own, allowing you to stop early if a simpler tier already eliminates 90% of the friction.

---

## Phased Build Plan (`v0.2.0`)

| Phase | Scope | Status | Exit / Verification Gate |
| --- | --- | --- | --- |
| **Phase 1** *(Go Core & Schema v2)* | Daemon (`flock` `daemon.lock`), pure-Go SQLite store (`PRAGMA user_version = 2`), bounded project/worktree identity (submodule-safe), CLI (`port-authority`, `pa` shorthand), 2-tool MCP (`claim_ports`, `stop_ports`) | Complete (`v0.2.0`) | Stable non-overlapping blocks across repos + worktrees; offline reservations survive restart; v0.1 databases migrate cleanly; `tools/list` ~682 bytes. |
| **Phase 2** *(Discovery, Guard & Runner)* | Batched `lsof` / `netstat` discovery, observe-without-lease grouping, multi-PID dedup, container CWD filter, 82-block denylist, framework launcher (`run` + staggered `watchBoundPort`), semantic shell guard (`guard check`, `guard session-start`), observed ephemeral-port stop safety | Complete (`v0.2.0`) | Repos group under Active without auto-allocating blocks; `guard check` blocks foreign kills without false-positiving git/ssh commands; `run` injects Vite `--port`/`--strictPort` and tracks `procstart` / `PGID`. |
| **Phase 3** *(UDS-First Auth & Opt-In Web UI)* | `0600` `daemon.sock` default on Unix (zero TCP ports at rest), opt-in loopback TCP via `daemon --web` / `port-authority open` (`POST /api/web/enable` with `:0` fallback), `pa_session` cookie + strict `Origin`/`Sec-Fetch-Site`, calm embedded dashboard | Complete (`v0.2.0`) | Zero TCP ports bound at rest on Unix; `POST /api/web/enable` rejects TCP (`403`); unauthenticated `/api/state` returns `401`; zero HTTP install/uninstall endpoints; Impeccable detector returns `[]`. |
| **Phase 4** *(Direction A Native `NSMenu` App)* | Pure native Swift `AppKit` `NSStatusItem` + `NSMenu` (`~304px`, **zero `WebKit`**), `UnixSocketHTTPClient` over `daemon.sock`, `SMAppService`, safe `CLIInstaller`, native **Connect Claude Code…** diff sheet, version-skew auto-restart, app-first notarization/stapling release script | Complete (`v0.2.0`) | `otool -L` confirms zero `WebKit` linkage; `Info.plist` / `release-macos.sh` at `0.2.0`; `dist/Port Authority.app` bundles `port-authority` (+ `pa` symlink) and staples `.app` before Sparkle `.zip`/`.dmg`. |
| **Phase 5** *(Multi-Agent, Naming & Homebrew)* | Cursor/Codex/Antigravity adapters, Docker/OrbStack compose attribution, monorepo runner detection, optional 3rd `inspect_ports` tool, live Sparkle update check, public naming & Homebrew Cask | In Progress | Each additional agent adapter verified against a live install; installed `0.2.0` updates to `0.2.1` through Sparkle. |

---

## Detailed Phase Breakdown

### Phase 1: Go Core Daemon, Lease Store, CLI & 2-Tool MCP
- Pure-Go SQLite store (`PRAGMA user_version = 2`) inside a `0700` data directory with `origin`, `last_bound_at`, `proc_started_at`, and `observed_projects`.
- Bounded project identity resolver (stops before `$HOME` / `/Users` / `/Volumes` / volume roots / `/tmp` / `/`; resolves git submodules as `LeaseTypePrimary` on their superproject).
- Contiguous block allocator (`4100–4999`, stride `10`) with static browser-unsafe & tool-default denylist (**82 clean blocks**) and eager reclaim of deleted worktrees.
- Primary CLI binary `port-authority` (optional `pa` shorthand) with `daemon [--web]`, `open [--print-url] [--no-open]`, `claim`, `status`, `inspect`, `stop`, `release`, `run`, `export`, `install claude`, `uninstall claude`, `guard check`, `guard session-start`, `mcp`, and `version` (`0.2.0`).
- Compact 2-tool stdio JSON-RPC 2.0 MCP server (`claim_ports`, `stop_ports`, ~682-byte schema footprint) with `ServerInstructions`, `clientInfo.name` attribution, and `ClaimV2` one-port-per-slot responses (`running` vs `reserved`).

### Phase 2: Live OS Discovery, Semantic Guardrails & Framework Launcher
- Batched `lsof` + `ps` scanner keyed by `(address family, port)` to detect `SPLIT_BIND_CONFLICT` alongside `CROSS_PROJECT_SQUAT`.
- Observe-without-lease grouping: unleased git repos/worktrees show in **Active** with live-port protection and quiet inline `driftNote` labels; local infra (`Ollama`, `LM Studio`, `Redis`, `Postgres`, `Docker`, etc.) goes into **Services**; remaining listeners go into **Other**.
- Multi-PID same-port deduplication in observed/drifted projects and macOS container CWD filtering (`/Library/Containers/`, `/Library/Group Containers/`).
- Semantic shell-parser guard (`guard check`) using the `2s` warm cache (`FreshListeners`), fail-open default (`GUARD_FAIL_OPEN`) with `PA_GUARD_FAIL_CLOSED=1` opt-in, `block` exit `2` on stderr, and `warn` `hookSpecificOutput.additionalContext` JSON on stdout.
- Ownership-scoped `stop` matching verified `(PID, ProcStartedAt)` runs or `cwd`; project-wide observed stops skip unverified ephemeral ports `>= 49152` (`port-*`) unless targeted explicitly via `--slot`.
- `run` launcher injecting framework-specific flags (`--port`/`--strictPort` for Vite, `--` separator for `npm run`), tracking `procstart` + `PGID`, and running staggered `watchBoundPort` (`1.5s / 5s / 11s`).

### Phase 3: UDS-First Transport Security & Opt-In Web UI
- `0600` `daemon.sock` Unix domain socket default on Unix (zero TCP ports bound at rest) + `flock` `daemon.lock`.
- Opt-in loopback TCP dashboard enabled via `port-authority daemon --web` or lazily via UDS-only `POST /api/web/enable` (`port-authority open`), with ephemeral `:0` fallback when `:4040` is occupied.
- Per-launch `dashboard.token` cookie (`pa_session`, `HttpOnly; SameSite=Strict`), strict exact-loopback `Origin` / `Sec-Fetch-Site` checks, and minimal unauthenticated `GET /api/health`.
- Zero-dependency embedded dashboard (`//go:embed`) with **Conflicts** (hidden when empty), **Active** (leased + observed with `Pin block`), collapsed **Services** / **Reserved** / **Other**, filterable **Activity**, and read-only **Agents** status modal (no HTTP install/uninstall endpoints).

### Phase 4: Pure Native Swift `NSMenu` App & Release Pipeline
- **Direction A — Pure Native `NSMenu`** (`~304px`, zero `WKWebView` / zero `WebKit` linkage) talking directly over `daemon.sock` via `UnixSocketHTTPClient`.
- Native rows for Status, conditional Conflicts, Live (observed + leased with inline drift notes & native submenus), collapsed Services / Reserved / Other, `Kill Guard` toggle, `Agents · Claude Code` diff preview `NSAlert` sheet, and `Open Web Dashboard…` (`⌘O`).
- Version-skew auto-restart comparing `/api/health` `version` against `CFBundleShortVersionString` (`0.2.0`), safe `CLIInstaller`, and app-first notarization/stapling in `scripts/release-macos.sh`.

### Phase 5: Future Extensions (P2 & P3)
- **P2:** Cursor, Codex, and Antigravity MCP + deny-hook adapters (including native Antigravity `hooks.json` `PreToolUse` / `SessionStart` adapter support; each live-tested), dogfooding decision on optional 3rd read-only `inspect_ports` tool, monorepo/framework detection (`turbo`, `nx`, hardcoded `vite.config.*`), Docker Desktop / OrbStack compose label attribution, and `roots/list`-free path inference audit.
- **P3:** Final public project/CLI/Homebrew naming, live Sparkle auto-update verification (`0.2.0` → `0.2.1`), and Homebrew Cask. (Sparkle 2 integration, `docs/appcast.xml`, and signed/notarized/stapled universal `.dmg` packaging shipped in `493d312`.)

---

## Next Steps (after `v0.2.0`)

Open work as of December 27, 2026, most urgent first. Items 1–2 close out the fixes already on `main` under **Unreleased** in `CHANGELOG.md` (commit `582bd07`); the rest are gaps and decisions found while verifying `v0.2.0`.

| # | Next step | Why | Done when |
| --- | --- | --- | --- |
| 1 | **Release `0.2.1`** with the run-identity and upgrade fixes (`582bd07`). Built, signed, notarized, and prepared for `docs/appcast.xml`; awaiting push and GitHub Release publish. | A v0.1 database upgraded to `0.2.0` can still have `stop` signal an unrelated process that inherited a recorded PID; the fix is on `main` but not yet published in a release. | Signed, notarized `0.2.1` is published and an installed `0.2.0` updates to it through Sparkle. |
| 2 | **Run the Windows process-identity code on Windows.** `go test ./internal/procstart` at minimum. | `procstart_windows.go` now reads the real creation time, but it has only been cross-compiled and vetted; CI builds the Windows binary without running tests. | The `procstart` tests pass on a Windows machine, and `stop` is seen to leave a recycled PID alone there. |
| 3 | **Extend `run` port injection** in `internal/runner/framework.go` to servers that ignore `PORT`: Angular (`ng serve`), webpack-dev-server, and Django `runserver`. | These start on their default port; `watchBoundPort` warns about the drift but the server is not moved. | Each has a case in `framework_test.go` and binds its assigned slot. |
| 4 | **Resolve workspace-filtered scripts** (`pnpm --filter <pkg> dev`, `pnpm -C <dir> dev`, `yarn workspace <pkg> dev`). | Framework detection reads only the `package.json` in the working directory, so a filtered Vite app gets `PORT` alone. Overlaps the Phase 5 monorepo detection item. | Detection reads the target package's script; covered in `framework_test.go`. |
| 5 | **Decide: ephemeral listeners on leased projects.** A project-wide `stop` on an observed project skips unverified listeners on ports `>= 49152`; on a leased project it signals every listener whose cwd is the project. | The two paths disagree, and the leased path can stop a helper process that is not a dev server. | One rule applies to both, with a test in `internal/broker`. |
| 6 | **Decide: scope of legacy slot moves.** `assignSlots` moves an unpinned slot off any denied port on the next claim, including tool defaults such as `4200`, not only browser-blocked `4190`. | Moving a working slot is a visible change for someone upgrading from v0.1; restricting it to browser-unsafe ports is a one-line change. | The choice is recorded under Design Decisions. |
| 7 | **Decide: PID match for `KillPort`.** It signals whatever process holds the port; the caller's expected PID is checked only when supplied. | Between the UI drawing a row and the click, the port can change hands. | Callers always send the PID they displayed, or the endpoint requires it. |
| 8 | **Keep run rows when a signal fails.** A project-wide `stop` deletes every verified run row for the lease even if `sendProcessSignal` returned an error. | The run is still alive but no longer tracked, so a later `stop` relies on cwd ownership alone. | Rows are deleted only for runs that were signalled; covered by a test. |
| 9 | **Publish the standalone CLI archives.** Run `make cli-release` and attach the output to the GitHub Release (see `scripts/MACOS_RELEASE.md`). | The script exists and has been test-built unsigned, but no release carries the archives yet, so the README's CLI-only download has nothing to point at. | A release lists the three archives and the checksums file, and the macOS binary, downloaded through a browser, shows the Developer ID in `codesign -dv --verbose=2` and runs without a Gatekeeper block. |
| 10 | **Give Linux discovery a working directory.** `internal/discovery/discovery_other.go` parses `lsof` for PID, command and port only; read `/proc/<pid>/cwd`, `cmdline` and the process group as well. | Without a cwd, Linux listeners are not grouped by project and `stop` cannot match by ownership, so the Linux archives stay experimental. | Linux listeners carry cwd, args and PGID; covered by a test that runs in CI. |

---

## Design Decisions (Locked In for `v0.2.0`)

| Decision | Choice | Alternatives Considered | Notes |
| --- | --- | --- | --- |
| **macOS menu-bar UI** | **Direction A — Pure Native `NSMenu`** (zero `WebKit`) | `WKWebView` popover, custom `NSPanel` | 0ms open latency, native vibrancy/VoiceOver/keyboard nav, talks directly over `daemon.sock`. |
| **Local transport** | **UDS-first (`0600` `daemon.sock`)**, opt-in TCP (`open` / `--web`) | Always-on TCP `:4040` | Zero TCP ports bound at rest on Unix; falls back to ephemeral `:0` when `:4040` is occupied. Windows binds TCP at boot. |
| **MCP tool surface** | **2-tool broker** (`claim_ports`, `stop_ports`) | 5-tool v0.1, 3-tool (+`inspect_ports`), supervised launcher | ~682-byte schema footprint; `inspect_ports` deferred to P2 pending dogfooding. |
| **Primary binary name** | `port-authority` (`pa` optional shorthand) | `pa` only | Avoids colliding with npm's `pa` binary and PyPI's `pa` CLI inside hook/MCP configs. |
| **Default port pool** | `4100–4999` (**82 clean blocks** of 10) | Extend with secondary range on exhaustion | Skips browser-unsafe ports (`4190`) and tool defaults (`4173`, `4200`, `4222`, `4317`, `4318`, `4321`, `4444`, `4566`). |
| **Worktree lease policy** | Observe first; sibling contiguous block on claim | Single lease per repo | Eager reclaim removes deleted worktrees on reconcile so `.claude/worktrees/` churn does not exhaust the pool. |
| **Guard strictness** | `block` (exit `2`) for foreign kills; `warn` (`additionalContext`) for contested launches | `block` for both; `warn` for both | Fail-open default (`PA_GUARD_FAIL_CLOSED=1` overrides); non-sandbox boundary. |
| **Agent config mutation** | CLI + native Swift diff confirmation sheet only | HTTP endpoint or JS-to-native bridge | Never expose executable hook installation over HTTP or webview bridges. |
| **Contract file auto-write** | Opt-in (`autoWriteContracts: false`) | Auto-write on every claim | Avoids unexpectedly adding dotfiles into repos. |

---

## Competitive Landscape Matrix

Reconciled competitive landscape verified against live sources (December 2026):

| Tool | Category | Strengths | Key Gaps vs. Port Authority |
| --- | --- | --- | --- |
| **[`marcellosso/localhost`](https://github.com/marcellosso/localhost)** (`getlocalhost.app`) | MIT SwiftUI/Tauri desktop process supervisor + `localhost mcp` | Unified GUI/agent core, dependency ordering, merged logs, SSH remote boxes, auto-installs MCP/skill into Claude Code, Cursor, and Codex. | Heavy supervisor replacement (~15 MCP tools); does not silently govern servers started outside it or enforce `PreToolUse` kill blocking. |
| **[`dooly6276/claude-bulkhead`](https://github.com/dooly6276/claude-bulkhead)** | Multi-agent `PreToolUse` hook scripts (plugin / `bulkhead setup <agent>`) | `port-guard`, `kill-guard`, `checkout-guard`; `bulkhead worktree add` writes a stable per-worktree `PORT` to `.env.local`. | Closest overlap on guards, but scripts only — no macOS menu-bar UI, no contiguous multi-service blocks, no live view of external servers. |
| **[`vercel-labs/portless`](https://github.com/vercel-labs/portless)** | Apache-2.0 (~13k stars) `.localhost` HTTPS reverse proxy | Clean named URLs (`myapp.localhost`), automatic HTTPS, worktree subdomain prefixes, skill + `portless mcp`. | Hides numeric ports (awkward for DB/worker/raw TCP stacks and OAuth callbacks); no kill guardrails or menu-bar app. |
| **[`tweakyourpc/portbroker`](https://github.com/tweakyourpc/portbroker)** | Named numeric port registry + CLI | Persistent named allocations, simple web view, `SIGTERM` UI kill, `install-skill`. | Single ports rather than contiguous project blocks; honor system only (cannot block rogue `kill -9`). |
| **[`HasanJahidul/localhost-mcp`](https://github.com/HasanJahidul/localhost-mcp)** | 5-tool reactive stdio MCP | Lets agents list active dev servers, spot conflicts, suggest free ports, and kill zombies. | Reactive only — no persistent project blocks, offline ownership, worktrees, shell guardrails, or GUI. |
| **[`n3r/port-registry`](https://github.com/n3r/port-registry)** | Go daemon, worktree-aware port registry (Homebrew tap) | Persistent per-worktree allocation via daemon. | No macOS menu-bar UI or active kill guardrails. |
| **[`PahEmprender/pahemprender-portkeep`](https://github.com/PahEmprender/pahemprender-portkeep)** | Native macOS menu-bar port registry with MCP & HTTP API | Menu-bar visibility paired with port registry and MCP. | No contiguous project blocks or semantic pre-command kill guardrails. |
| **Menu-bar monitors** (`PortDeck`, `PortRadar`, `LocalPorts`) | Passive macOS menu-bar apps | Native UX, zero-config discovery; `PortDeck` groups by git repo/worktree and Docker containers. | Observational only — no lease registry, offline ownership, MCP handshake, or kill protection. |

Other smaller tools doing per-worktree port allocation include `fairy-pitta/portree`, `rohansx/workz`, `cyucelen/isola`, `mostafasudo/worktree-compose`, and `silo-rs/silo`.

**Naming note:** `happycodelucky/porta` titles its README "Port Authority" and publishes the Rust crate `port-authority` with a similar goal. On npm, `pa` installs an unrelated `pa` binary (PyPI also has a `pa` CLI) and `port-authority` is an existing library. Homebrew core has no `pa`, `port-authority`, or `portauthority` formula or cask.
