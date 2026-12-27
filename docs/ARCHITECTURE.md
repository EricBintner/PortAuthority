# Architecture Specification (`v0.2.0`)

**Port Authority** is designed as a single-source-of-truth local daemon surrounded by thin, composable interfaces: a primary CLI (`port-authority`, optional `pa` shorthand), a compact 2-tool MCP server (`claim_ports`, `stop_ports`), semantic shell hooks (`guard session-start` / `guard check`), a pure native macOS `NSMenu` app (zero `WebKit`), and an opt-in embedded browser dashboard.

All state mutation flows through the daemon. Neither the UI, the MCP server, nor the hook scripts edit the lease store directly.

---

## System Overview

```mermaid
flowchart TD
    subgraph Clients["Clients and AI Coding Agents"]
        CLI["CLI (port-authority / pa)"]
        LLM["AI Coding Agents (Claude Code, etc.)"]
        Hooks["Hooks (SessionStart / PreToolUse)"]
        NativeMenu["macOS App (Pure Native NSMenu, zero WebKit)"]
        WebUI["Opt-In Web Dashboard (port-authority open)"]
    end

    subgraph Transports["Local Transports"]
        UDS["Unix Domain Socket (daemon.sock, 0600)"]
        TCP["Opt-In Loopback HTTP + SSE (pa_session cookie)"]
        MCP["MCP Server (stdio, 2 tools)"]
    end

    subgraph Daemon["Port Authority Daemon (v0.2.0, flock daemon.lock)"]
        Broker["Lease Broker & ClaimV2 Engine"]
        Reconciler["Live OS Reconciler (2s FreshListeners cache)"]
        Rules["Semantic Guard Evaluator (internal/guard)"]
        Contracts["Opt-In Contract Sync (.port-authority.json / .env.ports)"]
        Events["Event Bus (SSE + Audit Log)"]
    end

    subgraph Storage["Local State (0700 dir) and OS"]
        DB["SQLite v2 (registry.db, WAL)"]
        Proc["internal/procstart & internal/identity"]
        OS["OS Listening Sockets & Process Tree"]
        Repos["Project Repos & Git Worktrees"]
    end

    CLI --> UDS
    NativeMenu --> UDS
    Hooks --> UDS
    MCP --> UDS
    LLM --> MCP
    LLM --> Hooks
    WebUI --> TCP
    UDS --> Broker
    TCP --> Broker
    UDS --> Rules
    TCP --> Events
    Broker --> DB
    Broker --> Contracts
    Broker --> Events
    Contracts --> Repos
    Reconciler --> OS
    Reconciler --> Proc
    Reconciler --> DB
    Reconciler --> Events
    Rules --> DB
    Rules --> Reconciler
```

---

## Layer 1: Local Transport, Security & Daemon Lifecycle

### UDS-First Default (Zero TCP Ports at Rest on Unix)
- **Data directory (`0700`):** Resolved from `PA_DATA_DIR`, then `XDG_DATA_HOME/port-authority`, defaulting to `~/.local/share/port-authority`. Created and `chmod 0700` on `store.Open`.
- **Unix domain socket (`0600`):** `<dataDir>/daemon.sock` is always bound on Unix (`!windows`) and marked trusted via `api.WithTrustedConn(ctx, true)`. CLI, MCP, hooks, and the native macOS `NSMenu` app all talk directly over `daemon.sock`.
- **No TCP listener at rest on Unix:** Loopback TCP is started at daemon boot **only** if one of the following holds:
  - `--web` flag is passed to `port-authority daemon`
  - `--port` flag is explicitly passed
  - `PA_DAEMON_WEB=1` or `PA_DAEMON_PORT` is set
  - Running on Windows (always binds loopback TCP at boot)

### Opt-In Loopback Web Dashboard (`POST /api/web/enable`)
- Calling `port-authority open [--print-url] [--no-open]` or clicking **`Open Web Dashboard…`** in the macOS menu calls `POST /api/web/enable` over `daemon.sock`.
- **UDS-only enforcement:** `handleWebEnable` rejects non-trusted (TCP) callers with `403 Forbidden`.
- **Dynamic fallback port:** Attempts `127.0.0.1:4040` first; if occupied (e.g., by `ngrok`), falls back to an ephemeral loopback port (`127.0.0.1:0`) without overwriting saved config, updates `daemonOrigin` safely under a `sync.RWMutex`, and returns `{ "ok": true, "url": "http://127.0.0.1:<port>/?token=<tok>", "addr": "127.0.0.1:<port>" }`.
- **Token & CSRF protection over TCP:**
  - Per-launch 32-byte hex `dashboard.token` (`0600` in data dir).
  - `GET /?token=<tok>` sets `pa_session` cookie (`HttpOnly; SameSite=Strict; Path=/`).
  - All `/api/*` routes except minimal `GET /api/health` require `pa_session`, `Authorization: Bearer`, or `X-PA-Token` (`401` otherwise).
  - Unauthenticated `GET /api/health` omits `storePath` and `uptimeSeconds`.
  - Strict DNS-rebinding (`Host` must be loopback), `Sec-Fetch-Site` (`""`, `"same-origin"`, or `"none"`), and exact loopback host+port `Origin` match against `Host` / `daemonOrigin`.
  - **No HTTP agent-install endpoint:** `/api/agents/install` and `/api/agents/uninstall` do not exist.

> **Security boundary:** The `0700` data dir, `0600` `daemon.sock`, and `dashboard.token` protect against other OS users and cross-origin browser pages — not against arbitrary processes running as your own user.

### Single-Instance Lock & Version-Skew Auto-Restart
- **`daemon.lock` (`flock`):** Acquired exclusively on startup (`cmd/port-authority/lock_unix.go`) so only one daemon owns the SQLite registry and removes stale `daemon.sock` on startup/shutdown.
- **Version-skew auto-restart:** Both `client.EnsureDaemon` and `DaemonManager.swift` compare `/api/health` `version` against the running binary / bundle version. On mismatch (including legacy v0.1 TCP-only daemons), they invoke `POST /api/daemon/shutdown` (trusted socket or valid token only; `SIGTERM` fallback), wait for exit, and spawn the updated binary (preserving `--data-dir` if `PA_DATA_DIR` is set).

---

## Layer 2: Authority Store, Identity & Allocator

### Persistent SQLite Schema v2 (`internal/store/store.go`)
Single SQLite file (`<dataDir>/registry.db`) via pure-Go `modernc.org/sqlite` with WAL mode, `busy_timeout=5000`, `foreign_keys=ON`, and `PRAGMA user_version = 2` idempotent migrations. A database whose `user_version` is higher than the binary supports is refused (`store.ErrSchemaTooNew`) before any table is created or altered:

| Table | Purpose / v2 Columns |
| --- | --- |
| `projects` | Project and linked-worktree leases (adds v2 `origin` — `'user'`, `'agent'`, or `'observed'` — and `last_bound_at`). |
| `slots` | Named port assignments inside a lease (`offset`, `port`, `pinned`). |
| `protected_ports` | Contested default rules (`3000`, `3001`, `4000`, `5173`, `5174`, `8000`, `8080`, `8888`, `9000`) and user pins. |
| `handshake_events` | Rolling audit log (capped at 1,000 events; includes `GUARD_FAIL_OPEN`). |
| `managed_runs` | Active processes started by `port-authority run` (adds v2 `proc_started_at`). |
| `observed_projects` | v2 table tracking unleased git repos/worktrees (`worktree_path`, `repo_root`, `name`, `branch`, `last_ports_json`, `last_seen_at`) **without** creating lease rows in `projects`. |
| `config` | Serialized `AuthorityConfig` JSON. |

### Process Start-Time Verification (`internal/procstart/`)
- Unix (`!windows`): `StartTime(pid)` queries `ps -o lstart= -p <pid>` and returns a trimmed deterministic string.
- Windows: opens the process and returns its creation time from `GetProcessTimes` (100ns ticks as a decimal string); a process that has exited counts as not found. Compile-checked only — not yet run on Windows.
- `StartTime` returns `procstart.ErrNotFound` when no live process has that PID, and a different error when the lookup itself failed (for example `ps` timing out under load).
- Stored on `managed_runs.proc_started_at` and verified before signalling so recycled PIDs are never killed. The broker sorts each row into one of three states:

| State | Condition | Action |
| --- | --- | --- |
| Verified | PID is live and its start time matches | May be signalled. |
| Gone | Process not found, start time differs, or the row has no recorded start time (rows migrated from v0.1) | Row is deleted; nothing is signalled. |
| Unknown | The lookup failed | Row is kept; nothing is signalled. |

### Bounded Project Identity (`internal/identity/`)
- Canonicalizes path and locates `.git` directory or file.
- **Walk-up bounds:** Stops before `$HOME`, `/Users`, `/Volumes` (and `/Volumes/<name>` mount roots), `/tmp`, `/private/tmp`, and `/`. Passing `/` or `$HOME` returns `Source: "system"` so discovery never treats home directories or roots as projects.
- **Git submodule resolution:** When a `.git` file points inside `<super>/.git/modules/<name>`, resolves it to the enclosing superproject as `LeaseTypePrimary` rather than an orphaned linked worktree.
- **Linked worktrees:** Derive shared `commonRepoRoot` (`parentLeaseId`) and distinct `worktreePath` / branch (sibling lease key).
- **Non-git fallback:** Walks up to nearest manifest (`package.json`, `pyproject.toml`, `Cargo.toml`, `go.mod`, `docker-compose.yml`) within the same bounds.

### Contiguous Block Allocator & 82-Block Denylist (`internal/broker/denylist.go`)
- **Default pool:** `4100–4999`, stride `10` (90 raw blocks).
- **Static denylist:** Skips browser-unsafe ports (WHATWG/Chromium/Firefox/Safari list, including `4190` ManageSieve) and well-known tool defaults inside `4100–4999`: `4173` (Vite preview), `4190`, `4200` (Angular), `4222` (NATS), `4317`/`4318` (OTel), `4321` (Astro), `4444` (Selenium), and `4566` (LocalStack). That skips 8 blocks, leaving **82 clean contiguous blocks**.
- **Deterministic slot offsets:** `+0 web`, `+1 api`, `+2 db`, `+3 cache`, `+4 worker`, `+5–+7 custom`, `+8 debug`, `+9 test`.
- **Eager worktree reclaim:** Deleted linked worktrees are reclaimed on reconcile so ephemeral `.claude/worktrees/` churn cannot exhaust the pool. Primary leases survive offline indefinitely until `port-authority release`.

---

## Layer 3: Live OS Discovery & Grouping (`internal/discovery/`)

### Batched Discovery & Warm Cache
- macOS (`discovery_darwin.go`): batched `lsof -nP -iTCP -sTCP:LISTEN` + `lsof -a -d cwd` + `ps -o args=`. Windows/other: `netstat` fallback.
- **2-second warm cache:** `b.FreshListeners(ctx, 2*time.Second)` serves bursts of `guard check` calls without forcing repeated OS scans.

### Grouping, Deduplication & Noise Filtering
- **Container CWD filtering:** `AnnotateProjectPath(cwd)` returns `("", "")` for paths containing `/Library/Containers/` or `/Library/Group Containers/` (and `identity.Source == "system"`), preventing macOS sandboxed extensions like `IPNExtension` (`.../Data`) from being mislabeled as a project named `'Data'`.
- **Observe-without-lease grouping:** Live listeners inside unleased git repos/worktrees group into **Active** (`origin: "observed"`) with live-port protection and quiet inline `driftNote` annotations — zero rows inserted into `projects`.
- **Local Services:** Daemons matched by process/args (`Claude Code Router`, `LM Studio`, `Ollama` → `ai`; `Postgres`, `Valkey`, `Redis`, `MySQL`, `MariaDB`, `MongoDB` → `database`; `Docker`, `OrbStack` → `container`) sit quietly under **Services**.
- **Other:** Remaining non-system, non-repo listeners appear under **Other**.
- **Multi-PID same-port deduplication:** Within each observed or drifted project worktree, duplicate listeners sharing the same `Port` collapse to one entry preferring: (1) non-`port-*` slot name, (2) specific `Framework` differing from raw `Command`, (3) smallest `PID` — while preserving any non-empty `driftNote`.
- **Real Conflicts only:** Discovery keys listeners by `(address family, port)` and promotes only **`CROSS_PROJECT_SQUAT`** and **`SPLIT_BIND_CONFLICT`** into `StateSnapshot.Conflicts`.

---

## Layer 4: Handshake, Guardrails, Runner & Installer

- **2-Tool MCP (`internal/mcp/server.go`):** `claim_ports` and `stop_ports` (~682-byte schema footprint), `ServerInstructions`, `clientInfo.name` attribution, `ClaimV2` one-port-per-slot (`running` vs `reserved`) response. See [`docs/HANDSHAKE_PROTOCOL.md`](HANDSHAKE_PROTOCOL.md).
- **Semantic Guard (`internal/guard/`):** Shell-parser (`parser.go`) + rule evaluator (`guard.go`) using the 2s warm cache. Ignores quoted commit strings and `ssh` remote commands. Exits `2` on `block`; emits `PreToolUse` `hookSpecificOutput.additionalContext` JSON on `warn`; logs `GUARD_FAIL_OPEN` on fail-open (`PA_GUARD_FAIL_CLOSED=1` overrides).
- **Framework Runner (`internal/runner/framework.go`):** Detects `vite`, `astro`, `nuxt`, `next`, `uvicorn`, `fastapi`, `flask` (direct args and `package.json` scripts), injects flags (`--port`/`--strictPort` for Vite, `--` separator for `npm run`), tracks `procstart` + `PGID`, and runs staggered `watchBoundPort` (`1.5s / 5s / 11s`).
- **Observed Stop Guard (`internal/broker/broker.go`):** Project-wide `StopProject` on unleased `origin="observed"` repos skips unverified ephemeral ports `>= 49152` with `port-*` slot names unless targeted explicitly by `--slot`.
- **Manifest-Backed Claude Code Installer (`internal/installer/`):** `claude.go` + `orderedjson.go` perform order-preserving, non-destructive merges on Claude Code settings and `~/.claude.json`, recording backups in `<dataDir>/install-manifest.json` for exact restoration via `port-authority uninstall claude`. Rejects DMG/AppTranslocation paths unless `--allow-dev-path` is passed.

---

## Layer 5: HTTP + SSE API (`internal/api/server.go`)

All routes accept trusted UDS connections over `daemon.sock`; over loopback TCP, all routes except minimal `GET /api/health` require a valid `pa_session` cookie, `Authorization: Bearer`, or `X-PA-Token`.

| Method | Path | Transport / Auth | Purpose |
| --- | --- | --- | --- |
| `GET` | `/api/health` | Public (minimal over TCP) | Liveness, version, counts (`storePath`/`uptimeSeconds` omitted unauthenticated over TCP). |
| `GET` | `/api/state` | UDS or Token | Full `StateSnapshot` (`activeProjects`, `idleProjects`, `conflicts`, `services`, `otherListeners`, `guardActive`, `agents`, `events`, `config`). |
| `GET` | `/api/events` | UDS or Token | SSE stream pushing live state updates. |
| `POST` | `/api/web/enable` | **UDS only** (`403` over TCP) | Lazily starts loopback TCP web server (fallback `:0` if `:4040` occupied) and returns authenticated URL. |
| `POST` | `/api/projects/claim` | UDS or Token | Full `ClaimResponse` (used by CLI & web `Pin block` / `Reserve`). |
| `POST` | `/api/projects/claim-v2` | UDS or Token | Compact `ClaimV2Response` (one port per slot, `running` vs `reserved`). |
| `POST` | `/api/projects/stop` | UDS or Token | Ownership-scoped stop by request body (`project_path`/`lease_id`, optional `slot`). |
| `POST` | `/api/projects/{id}/stop` | UDS or Token | Ownership-scoped stop by lease ID. |
| `POST` | `/api/projects/release` | UDS or Token | Release lease by body. |
| `POST` | `/api/projects/{id}/release` | UDS or Token | Release lease by ID. |
| `POST` | `/api/projects/{id}/lock` | UDS or Token | Toggle `locked` flag. |
| `POST` | `/api/projects/{id}/runs` | UDS or Token | Register managed run (`pid`, `pgid`, `procStartedAt`). |
| `DELETE` | `/api/projects/{id}/runs/{runId}` | UDS or Token | Unregister managed run on exit. |
| `GET` | `/api/ports/{port}` | UDS or Token | Inspect port ownership, policy, and live process. |
| `POST` | `/api/ports/{port}/adopt` | UDS or Token | Assign a contiguous block to an unmanaged listener's project. |
| `POST` | `/api/ports/{port}/kill` | UDS or Token | Explicit user-initiated PID termination. |
| `POST` | `/api/guard/check` | UDS or Token | Evaluate candidate shell command against warm cache. |
| `POST` | `/api/guard/fail-open` | UDS or Token | Record best-effort `GUARD_FAIL_OPEN` event. |
| `GET` | `/api/agents/status` | UDS or Token | Read-only agent install/MCP/hooks status. |
| `POST` | `/api/daemon/shutdown` | UDS or Token | Graceful daemon shutdown (used for version-skew restarts). |
| `GET` / `PATCH` | `/api/config` | UDS or Token | Read or update `AuthorityConfig`. |
| `GET` | `/api/export` | UDS or Token | Export JSON registry snapshot. |

---

## Core Data Models (`internal/model/types.go`)

```ts
export type LeaseType = "primary" | "worktree";
export type LeaseOrigin = "user" | "agent" | "observed";
export type GuardMode = "off" | "warn" | "block";
export type PortPolicy = "leased" | "contested" | "pinned" | "system";

export type DriftAlertKind =
  | "PORT_DRIFT"
  | "CONTESTED_DEFAULT"
  | "CROSS_PROJECT_SQUAT"
  | "AUTO_INCREMENT_SUSPECTED"
  | "SPLIT_BIND_CONFLICT";

export type HandshakeEventKind =
  | "LEASE_GRANTED"
  | "LEASE_RETURNED"
  | "LEASE_RELEASED"
  | "PORT_INSPECTED"
  | "GUARD_WARNED"
  | "GUARD_BLOCKED"
  | "GUARD_FAIL_OPEN"
  | "PROJECT_STOPPED"
  | "DRIFT_DETECTED"
  | "PORT_ADOPTED";

export interface ProjectLease {
  id: string;
  name: string;
  repoRoot: string;
  worktreePath: string;
  branch?: string;
  leaseType: LeaseType;
  parentLeaseId?: string;
  rangeStart: number;
  rangeEnd: number;
  rangeSize: number;
  slots: PortSlot[];
  locked: boolean;
  origin?: LeaseOrigin;
  lastBoundAt?: string;
  createdAt: string;
  lastActiveAt: string;
  expiresAt?: string;
}

export interface ManagedRun {
  id: string;
  leaseId: string;
  slotName: string;
  port: number;
  pid: number;
  pgid: number;
  command: string;
  startedAt: string;
  procStartedAt?: string;
}

export interface SlotView {
  name: string;
  offset: number;
  port: number;
  status: "live" | "reserved";
  url: string;
  listener?: LiveListener;
  squattedBy?: string;
  driftNote?: string;
  description?: string;
  pinned?: boolean;
}

export interface ProjectGroup {
  lease: ProjectLease;
  status: "active" | "idle";
  origin?: LeaseOrigin;
  liveCount: number;
  slots: SlotView[];
  children?: ProjectGroup[];
}

export interface ServiceGroup {
  key: string;
  name: string;
  category: string; // "ai" | "database" | "container"
  listeners: LiveListener[];
}

export interface ObservedProject {
  worktreePath: string;
  repoRoot: string;
  name: string;
  branch?: string;
  lastPorts?: Record<string, number>;
  lastSeenAt: string;
}

export interface AgentInstallStatus {
  agent: string;
  installed: boolean;
  mcpConfigured: boolean;
  hooksConfigured: boolean;
  binaryPath?: string;
  details?: string;
}

export interface ClaimV2Response {
  project: string;
  leaseId?: string;
  ports: Record<string, { port: number; state: "running" | "reserved"; url?: string }>;
  note: string;
}

export interface StopV2Response {
  project: string;
  stopped: { slot?: string; port: number; pid: number; pgid?: number }[];
  skippedForeign: { port: number; pid: number; reason: string; owner_lease?: string; project_name?: string }[];
  note: string;
}

export interface StateSnapshot {
  updatedAt: string;
  health: HealthResponse;
  pool: PoolStats;
  activeProjects: ProjectGroup[];
  idleProjects: ProjectGroup[];
  unmanaged: UnmanagedGroup[];
  alerts: DriftAlert[];
  conflicts: DriftAlert[];
  services: ServiceGroup[];
  otherListeners: LiveListener[];
  guardActive: boolean;
  agents?: AgentInstallStatus[];
  events: HandshakeEvent[];
  config: AuthorityConfig;
  protectedPorts: ProtectedPort[];
  systemPorts?: LiveListener[];
}
```

---

## Implementation Stack

| Layer | Technology | Rationale |
| --- | --- | --- |
| **Core binary (`port-authority`)** | **Go 1.25+** (`CGO_ENABLED=0`) | Single ~11 MB native binary, zero runtime prerequisites, sub-5ms `guard check` startup, universal macOS (`arm64` + `amd64`) and experimental Windows (`pa.exe`). |
| **Lease store** | **SQLite** (`modernc.org/sqlite`, schema v2) | WAL mode, single-file durability inside `0700` dir, zero CGo dependency. |
| **macOS menu-bar app** | **Pure Native Swift / AppKit** (`NSStatusItem` + `NSMenu`, **zero `WebKit`**) | Zero open latency, native vibrancy/VoiceOver/keyboard nav, `UnixSocketHTTPClient` over `daemon.sock`, `SMAppService` login item, native diff preview `NSAlert` sheet, safe `CLIInstaller`. |
| **Embedded web dashboard** | Vanilla HTML/CSS/JS via `//go:embed` | Opt-in via `port-authority open` / `daemon --web`, zero Node build step, token-cookie auth, safe DOM builders. |
| **MCP server** | Built-in JSON-RPC 2.0 over stdio | 2 tools (`claim_ports`, `stop_ports`), ~682-byte schema footprint, `ServerInstructions`. |
| **Windows (experimental)** | Same Go binary (`pa.exe`) | Loopback TCP always enabled at boot; CLI, daemon, MCP, guard, and browser UI. |
