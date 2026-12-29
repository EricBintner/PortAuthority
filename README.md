<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/banner-light.svg">
  <img src="assets/banner-light.svg" alt="Port Authority" width="100%">
</picture>

<p align="center">
  <a href="CHANGELOG.md"><img src="https://img.shields.io/badge/version-0.2.1-0038A8?style=flat-square" alt="Version 0.2.1"></a>
  <img src="https://img.shields.io/badge/macOS_13%2B_%C2%B7_Go_1.26-111318?style=flat-square" alt="macOS 13+ · Go 1.26">
  <img src="https://img.shields.io/badge/transport-zero_TCP_at_rest-111318?style=flat-square" alt="Zero TCP at rest">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-0038A8?style=flat-square" alt="License: MIT"></a>
</p>

<img align="right" src="assets/menu-preview.png" alt="Port Authority macOS menu bar showing live project ports, worktree blocks, and drifted port indicators" width="350">

Port Authority gives every project and git worktree its own persistent localhost port block so parallel AI coding agents stop colliding on default ports or killing each other's dev servers. It ships as a pure native Swift macOS menu-bar utility (zero `WebKit`) bundling a standalone Go binary (`port-authority`, with optional `pa` shorthand), communicating over a private `0600` Unix domain socket with zero TCP ports open at rest.

## Why Port Authority

When multiple AI coding agents (Claude Code, Cursor, Antigravity, Codex) work concurrently across repos and git worktrees, localhost breaks in four predictable ways:

- **No default-port collisions:** Assigns non-overlapping blocks instead of letting every session grab `3000`, `5173`, `8000`, or `8080`.
- **No silent port drift:** Prevents frameworks like Vite and Next.js from quietly incrementing `5173 → 5174` and breaking fetch URLs, CORS allowlists, OAuth callbacks, and E2E tests.
- **No sibling `kill -9` accidents:** Blocks destructive commands like `lsof -ti:3000 | xargs kill -9`, `pkill node`, or `npx kill-port` targeting another project's running process.
- **Persistent offline reservations:** Passive port monitors only see live sockets; Port Authority remembers each project's and worktree's block even when servers are stopped.

<br clear="right" />

---

## Quick Start

### 1. Install (macOS)

**Signed DMG (recommended):** download `PortAuthority-v0.2.1-universal.dmg` from [GitHub Releases](https://github.com/EricBintner/PortAuthority/releases) (universal `arm64` + `x86_64`, Developer ID signed & Apple notarized, with automatic updates via Sparkle 2 under **Check for Updates…**), drag **Port Authority.app** into `/Applications`, and launch it.

**Build from source:** install the app bundle to `/Applications` rather than running hooks from a mounted DMG or removable drive:

```bash
make mac-app
cp -R "dist/Port Authority.app" "/Applications/Port Authority.app"
open "/Applications/Port Authority.app"
```

Expose `port-authority` on your `PATH` via the menu-bar item **"Install 'port-authority' CLI to PATH…"** (adds an optional `pa` symlink only when no unrelated `pa` exists on `PATH`), or symlink it manually:

```bash
ln -sf "/Applications/Port Authority.app/Contents/MacOS/port-authority" ~/.local/bin/port-authority
```

For a **CLI-only** install (without the menu-bar app), download the archive for your platform from [GitHub Releases](https://github.com/EricBintner/PortAuthority/releases), check it against `port-authority-vX.Y.Z-checksums.txt`, and unpack the binary onto your `PATH`:

| Platform | Archive | Notes |
| --- | --- | --- |
| macOS (Apple silicon and Intel) | `port-authority-vX.Y.Z-darwin-universal.tar.gz` | Developer ID signed and Apple notarized. |
| Linux x86-64 | `port-authority-vX.Y.Z-linux-amd64.tar.gz` | Experimental. |
| Linux arm64 | `port-authority-vX.Y.Z-linux-arm64.tar.gz` | Experimental. |

```bash
shasum -a 256 -c port-authority-vX.Y.Z-checksums.txt --ignore-missing
tar -xzf port-authority-vX.Y.Z-darwin-universal.tar.gz -C ~/.local/bin port-authority
```

Linux builds are tested in CI but have not been run end to end. Listener discovery there needs `lsof` and does not yet read each process's working directory, so live servers are not grouped by project and `stop` only reaches servers started with `port-authority run`.

Or build from source:

```bash
make build
cp bin/port-authority ~/.local/bin/port-authority
```

*(Make sure `~/.local/bin` is on your `PATH`.)*

### 2. Connect Your Agent

**Claude Code** (MCP server + `SessionStart` / `PreToolUse` hooks, backed by an atomic manifest for clean uninstall; also available in the menu-bar app under **Agents · Claude Code**):

```bash
port-authority install claude --dry-run   # Preview exact MCP + hook diff
port-authority install claude             # Register MCP server + hooks
port-authority uninstall claude           # Restore touched entries from manifest
```

**Antigravity** (MCP): add `"port-authority"` to `~/.gemini/config/mcp_config.json` (preserving any existing `mcpServers` entries), using an absolute path to `port-authority`:

```json
{
  "mcpServers": {
    "port-authority": {
      "command": "/Users/<you>/.local/bin/port-authority",
      "args": ["mcp"]
    }
  }
}
```

Start a new Antigravity session (or open **Additional Options (...) > MCP Servers**) to confirm `claim_ports` and `stop_ports` are connected. Native Antigravity `hooks.json` (`PreToolUse` / `SessionStart`) adapter support is planned in [`docs/ROADMAP.md`](docs/ROADMAP.md#phase-5-future-extensions-p2--p3).

For starter configuration snippets across any supported tool:

```bash
port-authority setup [claude|cursor|antigravity|all]
```

### 3. Verify

```bash
port-authority status
```

---

## How It Works

```text
SessionStart  ──▶  claim_ports  ──▶  port-authority run  ──▶  PreToolUse guard  ──▶  stop_ports
export PA_PORT_*   assign block      inject slot flags        block foreign kills     stop owned PIDs
```

| Capability | Summary |
| --- | --- |
| **Observe-First Grouping** | Live listeners in git repos and linked worktrees appear under **Active** immediately with quiet inline drift notes — no block is allocated until claimed. Local infrastructure (`Ollama`, `LM Studio`, `Redis`, `Postgres`, `Docker`) groups quietly under **Services**. |
| **Durable Port Blocks (`4100–4999`)** | Claimed projects and worktrees receive a persistent contiguous block of 10 from **82 clean blocks** (skipping browser-unsafe ports and common tool defaults), with named slots (`web`, `api`, `db`, `worker`, `test`). |
| **2-Tool MCP Server** | `port-authority mcp` exposes only `claim_ports` and `stop_ports`, returning one unambiguous port per slot (`running` if live, `reserved` otherwise). |
| **Semantic Guardrails & Launcher** | `PreToolUse` (`guard check`) parses shell commands semantically, blocking foreign kills (exit `2`) and warning on contested launches. `port-authority run` injects framework port flags (e.g. Vite `--port` / `--strictPort`), tracks process identity, and warns if a child binds an unexpected port. |
| **Native `NSMenu` + Opt-In Web UI** | The primary macOS interface is a pure native Swift `NSMenu` (zero `WebKit`) talking over `daemon.sock`. Run `port-authority open` (`⌘O`) for the token-authenticated browser dashboard when you want a full view. |

---

## CLI Reference

The primary binary name is **`port-authority`**. An optional **`pa`** shorthand symlink is created during installation only when no unrelated `pa` exists on your `PATH`.

```bash
port-authority daemon [--web]                  # Start UDS-only daemon (or enable TCP dashboard at boot)
port-authority open [--print-url] [--no-open]  # Open opt-in web dashboard (ephemeral port if :4040 busy)
port-authority status [--json] [--show-system] # View active, observed, and reserved projects
port-authority claim [path] [--services web,api] [--worktree] [--write-contracts] [--json]
port-authority run [--slot web] [--cwd <dir>] -- <command...>
port-authority stop [path-or-id] [--slot <name>] [--signal SIGTERM|SIGKILL] [--json]
port-authority release [path-or-id] [--force] [--json]
port-authority inspect <port> [--json]         # Identify which project or PID owns a port
port-authority export                          # Export registry state as JSON
port-authority install claude [--dry-run] [--allow-dev-path] [--binary <path>]
port-authority uninstall claude                # Restore touched entries from manifest
port-authority mcp                             # Run stdio MCP server (claim_ports, stop_ports)
port-authority guard check [--cwd <dir>] [--cmd "<command>"] [--agent <name>] [--json]
port-authority guard session-start [--cwd <dir>] [--agent <name>]
port-authority setup [claude|cursor|antigravity|all]
port-authority version
```

---

## Native Menu Bar & Opt-In Web Dashboard

- **macOS menu-bar app:** Pure native Swift `AppKit` `NSMenu` (zero `WKWebView` / zero `WebKit` linkage) with instant open, native vibrancy, VoiceOver, and keyboard navigation — displaying Status, Conflicts (when present), Live projects, collapsed Services / Reserved / Other sections, Kill Guard toggle, and Claude Code diff preview sheet.
- **Opt-in web dashboard:** Launch via `port-authority open` (or `⌘O` in the menu bar) to inspect **Conflicts**, **Active**, **Services**, **Reserved**, **Other**, filterable **Activity**, and read-only **Agents** status behind a per-launch session token.

---

## Security Model

Port Authority keeps its daemon local-only by default: on Unix, it listens exclusively on a `0600` Unix domain socket (`daemon.sock`) inside a `0700` data directory with zero TCP ports bound at rest. Enabling the optional web dashboard binds loopback only and requires a per-launch `dashboard.token` exchanged for an `HttpOnly; SameSite=Strict` cookie with strict `Origin` / `Sec-Fetch-Site` checks. `guard check` prevents **accidental** cross-project kills and collisions by cooperating agents — it is **not** a sandbox against untrusted or malicious code running as your user. See [`SECURITY.md`](SECURITY.md) for the full threat model and private reporting details.

---

## How It Compares

<details>
<summary>Competitive landscape &amp; naming notes</summary>

Reconciled from live checks (December 2026) — see [`docs/ROADMAP.md`](docs/ROADMAP.md#competitive-landscape-matrix) for full details:

| Tool | Category | Strengths | Gap vs. Port Authority |
| --- | --- | --- | --- |
| **[`marcellosso/localhost`](https://github.com/marcellosso/localhost)** (`getlocalhost.app`) | MIT SwiftUI/Tauri desktop process supervisor + `localhost mcp` | Dependency ordering, merged logs, SSH remote boxes, auto-installs MCP/skill into Claude Code, Cursor, and Codex. | Full supervisor workflow replacement (~15 MCP tools); does not silently govern servers started outside it or enforce `PreToolUse` kill blocking. |
| **[`dooly6276/claude-bulkhead`](https://github.com/dooly6276/claude-bulkhead)** | Multi-agent `PreToolUse` hook scripts (plugin or `bulkhead setup <agent>`) | `port-guard`, `kill-guard`, `checkout-guard`; `bulkhead worktree add` writes a stable per-worktree `PORT` to `.env.local`. | Closest overlap on guards, but scripts only — no menu-bar UI, no contiguous multi-service blocks, no live view of servers started outside it. |
| **[`vercel-labs/portless`](https://github.com/vercel-labs/portless)** | Apache-2.0 (~13k stars) `.localhost` HTTPS reverse proxy + skill & `portless mcp` | Clean `myapp.localhost` URLs, auto-HTTPS, worktree subdomain prefixes, broad mindshare. | Hides numeric ports (awkward for DB/worker/raw TCP stacks and OAuth callbacks); no kill guardrails or macOS menu-bar UI. |
| **[`tweakyourpc/portbroker`](https://github.com/tweakyourpc/portbroker)** | Named single-port registry + `install-skill` + web view | Persistent named ports, safe `SIGTERM` UI kill, one-command skill installer. | Single ports rather than contiguous project blocks; honor system only (no shell kill blocking). |
| **[`HasanJahidul/localhost-mcp`](https://github.com/HasanJahidul/localhost-mcp)** | 5-tool reactive stdio MCP | Lightweight inspection, kill, and conflict suggestions. | Reactive only — no persistent blocks, worktrees, shell guardrails, or GUI. |
| **[`n3r/port-registry`](https://github.com/n3r/port-registry)** | Go daemon, worktree-aware port registry (Homebrew tap) | Persistent per-worktree allocation via daemon. | No macOS menu-bar UI or active kill guardrails. |
| **[`PahEmprender/pahemprender-portkeep`](https://github.com/PahEmprender/pahemprender-portkeep)** | Native macOS menu-bar port registry with MCP & HTTP API | Menu-bar visibility paired with port registry and MCP. | No contiguous project blocks or semantic pre-command kill guardrails. |
| **Menu-bar monitors** (`PortDeck`, `PortRadar`, `LocalPorts`) | Passive macOS menu-bar apps | Zero-config discovery; `PortDeck` groups by git repo/worktree and Docker containers. | Observational only — no lease registry, MCP handshake, or kill protection. |

Other smaller worktree/port helpers in this space include `fairy-pitta/portree`, `rohansx/workz`, `cyucelen/isola`, `mostafasudo/worktree-compose`, and `silo-rs/silo`.

**Naming note:** `aaronjwood/PortAuthority` is an unrelated Android network scanner, and `happycodelucky/porta` titles its README "Port Authority" (publishing the Rust crate `port-authority` for a similar port-leasing concept). On npm, `pa` installs a separate `pa` binary (PyPI also has a `pa` CLI) and `port-authority` is an existing library. Homebrew core currently has no `pa`, `port-authority`, or `portauthority` formula or cask. For that reason, Port Authority uses **`port-authority`** as its primary CLI binary in hook and MCP configs rather than `pa`.

</details>

---

## Building from Source & Project Layout

```bash
make test          # go test -race ./...
make build         # bin/port-authority (+ bin/pa symlink)
make mac-app       # dist/Port Authority.app (pure native NSMenu, zero WebKit)
make mac-universal # universal arm64 + x86_64 macOS bundle
make mac-release   # signed, notarized universal DMG + Sparkle EdDSA signature
make cli-release   # standalone CLI archives (signed macOS universal, Linux amd64/arm64) + checksums
make windows       # experimental Windows binary (dist/pa.exe)
```

```text
.
├── cmd/port-authority/  # Go CLI entrypoint & daemon host
├── internal/            # Broker, discovery, guard, installer, MCP, runner, store, API, web UI
├── macos/               # Pure native Swift AppKit NSMenu app (zero WebKit)
├── scripts/             # macOS build & notarized release scripts
├── assets/              # Brand SVGs & README menu bar preview
├── docs/                # Architecture, protocol, UI design & roadmap
└── .github/             # CI workflow, issue & PR templates
```

---

## Documentation & License

| Document | Contents |
| --- | --- |
| [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) | System design, UDS-first transport, SQLite schema v2, discovery, guardrails, API, and native `NSMenu` stack. |
| [`docs/HANDSHAKE_PROTOCOL.md`](docs/HANDSHAKE_PROTOCOL.md) | 2-tool MCP contracts, `SessionStart` / `PreToolUse` hooks, `run` launcher, and observed stop safety. |
| [`docs/UI_DESIGN.md`](docs/UI_DESIGN.md) | Dual-surface design: native `NSMenu` and opt-in embedded web dashboard. |
| [`docs/ROADMAP.md`](docs/ROADMAP.md) | Phased plan, locked-in `v0.2.0` decisions, upcoming P2/P3 work, and competitive matrix. |
| [`CHANGELOG.md`](CHANGELOG.md) | Release history and notable changes. |
| [`CONTRIBUTING.md`](CONTRIBUTING.md) | Development setup, verification checks, and pull request guidelines. |
| [`SECURITY.md`](SECURITY.md) | Threat model, security boundary, and vulnerability reporting. |
| [`LICENSE`](LICENSE) | MIT License. |
