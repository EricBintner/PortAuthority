# LLM Handshake & Enforcement Protocol

The **Handshake Protocol** is what separates Port Authority from passive port monitors and honor-system registries. Instead of hoping an AI coding agent remembers to check a port file, Port Authority establishes a compact, repeatable contract: **claim → reuse or run → scoped teardown**, backed by deterministic shell hooks (`SessionStart` + `PreToolUse`) when an agent goes off-script.

> **Binary naming:** The primary CLI binary in hook and MCP configs is **`port-authority`**. A **`pa`** shorthand symlink is created only when no unrelated `pa` exists on your `PATH` (or when it already points into `Port Authority.app`).

---

## Lifecycle Flow

```text
1. SessionStart   Hook reads existing lease/observed ports (read-only), exports
                  PA_PORT_<SLOT> to CLAUDE_ENV_FILE, emits additionalContext
       │
2. Claim          Agent calls MCP `claim_ports(project_path, services?)`
                  (Returns existing lease/observed ports OR allocates a fresh
                   contiguous block — one unambiguous port per slot)
       │
3. Scoped Exec    If state == "running", agent reuses the live port.
                  If state == "reserved", agent launches via:
                    port-authority run --slot <slot> -- <command>
                  (Injects PORT + framework flags, tracks procstart/PGID,
                   watches bound port at 1.5s / 5s / 11s)
       │
4. Guardrails     If agent goes off-script, PreToolUse (`guard check`) parses
                  the shell command semantically, blocks cross-project kills
                  (exit 2), and warns on contested launches (additionalContext)
       │
5. Teardown       Agent calls MCP `stop_ports(project_path, slot?)`
                  (Ownership-scoped stop; keeps offline reservations intact;
                   skips unverified ephemeral ports >= 49152 on observed repos)
```

---

## Compact 2-Tool MCP Server (`port-authority mcp`)

`port-authority mcp` runs as a stdio JSON-RPC 2.0 server (`protocolVersion: "2024-11-05"`). In `v0.2.0`, it intentionally exposes **exactly 2 tools** — `claim_ports` and `stop_ports` — with a **~682-byte** compact `tools/list` JSON schema footprint (legacy v0.1 tools `inspect_port`, `list_projects`, and `release_project` were removed from MCP to minimize prompt tokens and tool-selection confusion; use `port-authority inspect <port>` / `status` / `release` from the CLI when needed).

### `initialize` Handshake & `ServerInstructions`

- Captures `params.clientInfo.name` as `agentName` for the handshake audit log.
- Returns `serverInfo: { "name": "port-authority", "version": "0.2.0" }`.
- Returns concise `instructions` (`ServerInstructions`, 284 characters):

> `Before starting a dev server, call claim_ports(project_path, services?). If a port is already running, reuse it rather than starting another. Never kill processes by port or PID; call stop_ports(project_path, slot?) instead. If you hit EADDRINUSE, run 'port-authority inspect <port>'.`

### 1. `claim_ports`

Retrieves running or reserved ports for a project/worktree via `POST /api/projects/claim-v2` (`ClaimV2`). If the project has live observed listeners but no lease, or has an existing lease, live slots are returned as `"running"` so the agent reuses them instead of spawning a duplicate server. Otherwise, a contiguous block is allocated from `4100–4999` (82 clean blocks of 10, skipping browser-unsafe and tool-default ports) and slots are returned as `"reserved"`.

**Input Schema:**
```json
{
  "type": "object",
  "required": ["project_path"],
  "properties": {
    "project_path": {
      "type": "string",
      "description": "Absolute project or worktree path."
    },
    "services": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Service slot names."
    }
  }
}
```

**Output Payload (`ClaimV2Response` — compact single-line JSON):**
```json
{
  "project": "checkout-app",
  "leaseId": "checkout-app:a1f3c2",
  "ports": {
    "web": { "port": 4100, "state": "running", "url": "http://localhost:4100" },
    "api": { "port": 4101, "state": "reserved" }
  },
  "note": "Start api with: port-authority run --slot api -- <command>"
}
```

Each entry in `ports` maps one slot name to exactly one port with `state` equal to either `"running"` (already live — reuse it, `url` included when applicable) or `"reserved"` (offline — start it with `port-authority run --slot <slot> -- <command>`).

### 2. `stop_ports`

Safely terminates live processes owned by the named project (and optionally a single `slot`). Leaves offline reservations intact so the next launch reuses the same block.

**Input Schema:**
```json
{
  "type": "object",
  "required": ["project_path"],
  "properties": {
    "project_path": {
      "type": "string",
      "description": "Absolute project or worktree path."
    },
    "slot": {
      "type": "string",
      "description": "Optional slot name."
    }
  }
}
```

**Output Payload (`StopV2Response` — compact single-line JSON):**
```json
{
  "project": "checkout-app",
  "stopped": [
    { "slot": "web", "port": 4100, "pid": 48122, "pgid": 48122 }
  ],
  "skippedForeign": [],
  "note": "Stopped 1 process for checkout-app. Reservation 4100-4109 remains intact."
}
```

#### Ownership & Observed-vs-Leased Safety

- **Verified run tracking:** Processes launched via `port-authority run` store `(pid, pgid, proc_started_at)` (`internal/procstart`). On stop, the broker verifies process start time before signalling `-PGID` so recycled PIDs are never killed.
- **CWD ownership:** Live listeners whose resolved `inferredProjectPath` matches `lease.WorktreePath` may be stopped; listeners belonging to another project are recorded in `skippedForeign` and left untouched.
- **Observed ephemeral-port guard:** On unleased **observed** projects (`origin == "observed"`), a project-wide stop (`slot == ""`) **skips** unverified ephemeral helper ports where `port >= 49152` and slot name starts with `port-` (and no verified managed run PID/PGID matches). An explicit targeted stop (e.g., `--slot port-57581`) is still allowed.

---

## Claude Code Hooks

Both hooks are configured non-destructively by `port-authority install claude` (backed by `install-manifest.json` in the data dir for exact restore via `port-authority uninstall claude`).

### 1. `SessionStart` (`port-authority guard session-start`)

Runs at the start of an agent session to provide port context without allocating new leases:

1. Performs a **read-only** lookup of existing leased or observed ports for the current working directory.
2. If `CLAUDE_ENV_FILE` is set, appends `PA_PORT_<SLOT>=<port>` exports for each known slot so subsequent shell commands see them automatically.
3. Emits `SessionStart` hook JSON on `stdout`:
   ```json
   {
     "hookSpecificOutput": {
       "hookEventName": "SessionStart",
       "additionalContext": "Port Authority ports for checkout-app: web=4100 (running), api=4101 (reserved). Reuse running ports; start reserved ones with 'port-authority run --slot <slot> -- <cmd>'."
     }
   }
   ```

### 2. `PreToolUse` (`port-authority guard check`)

Reads the host hook JSON payload on `stdin` and inspects candidate shell commands before execution.

#### Semantic Shell Parser (`internal/guard/parser.go`)
Rather than brittle raw regex matching, `guard check` tokenizes and parses shell commands so harmless references are never false-positived:
- Quoted strings and commit messages (e.g., `git commit -m "kill stale session on localhost:5185"`) exit `0`.
- Remote commands over `ssh` (e.g., `ssh -p 2222 host 'pkill foo'`) exit `0`.
- Destructive process commands (`kill`, `killall`, `pkill`, `lsof ... | xargs kill`, `fuser -k`) and dev-server launches (`npm`/`pnpm`/`yarn`/`bun` dev/start/preview, `next`, `vite`, `nuxt`, `astro`, `uvicorn`, `fastapi`, `flask`, `rails s`, `python -m http.server`, `docker compose up`, or explicit contested ports `3000`, `3001`, `4000`, `5173`, `5174`, `8000`, `8080`, `8888`, `9000`) are evaluated against daemon state.

#### Warm Listener Cache
`guard.Evaluate` calls `b.FreshListeners(ctx, 2*time.Second)` so bursts of consecutive shell commands reuse a **2-second warm listener cache** instead of spawning full `lsof` scans on every invocation.

#### Decisions & Hook Output Format

| Decision | Exit Code | Channel | Payload / Behavior |
| --- | --- | --- | --- |
| **`allow`** | `0` | *(none)* | Command executes silently. |
| **`warn`** | `0` | `stdout` (JSON) | Emits `hookSpecificOutput` with `hookEventName: "PreToolUse"`, `permissionDecision: "allow"`, and `additionalContext` carrying the exact warning and suggested `port-authority run` command. |
| **`block`** | `2` | `stderr` (text) | Blocks execution and prints the `PORT AUTHORITY — BLOCK.` ruling naming the target PID/port, owning project/range, and safe alternative (`stop_ports` or `port-authority stop`). |

#### Fail-Open Default & `PA_GUARD_FAIL_CLOSED=1`
- **Default (fail-open):** If the daemon socket (`daemon.sock`) is unreachable, `guard check` exits `0` so a stopped daemon never bricks the user's shell, and records a best-effort `GUARD_FAIL_OPEN` event (`POST /api/guard/fail-open`).
- **Strict opt-in:** Set `PA_GUARD_FAIL_CLOSED=1` in the environment to block matched destructive commands when the daemon is offline.

> **Boundary note:** `guard check` prevents **accidental** cross-project kills and collisions. It is **not** a sandbox against untrusted or malicious code.

---

## Framework-Aware Launcher (`port-authority run`)

Usage:
```bash
port-authority run [--slot web] [--cwd <dir>] -- <command> [args...]
```

1. **Lease & environment:** Claims/fetches the project lease for `--cwd` (default: current directory), sets `PORT=<slotPort>`, `PA_PROJECT_ID`, `PA_RANGE_START`, `PA_RANGE_END`, and `PA_PORT_<SLOT>=<port>` for every slot, and prints `[port-authority] slot <slot> -> http://localhost:<port>` to `stderr`.
2. **Framework flag injection (`internal/runner/framework.go`):** Inspects direct command arguments and `package.json` `scripts[name]` (for `npm`, `pnpm`, `yarn`, `bun`). If `--port`, `-p`, or `--port=` is already present, flags are not duplicated:
   - **`vite`:** Appends `--port <port> --strictPort` (prefixed with `--` when invoked via `npm run <script>` without an existing `--`).
   - **`astro`, `nuxt`:** Appends `--port <port>` (prefixed with `--` for `npm run <script>` without `--`).
   - **`uvicorn`, `fastapi`:** Appends `--port <port>`.
   - **`flask`:** Sets `FLASK_RUN_PORT=<port>`.
   - **`next`:** Relies on `PORT=<port>` without duplicating `--port`.
3. **Process group & PID reuse protection:** Launches in a dedicated `PGID`, captures `procstart.StartTime(pid)`, registers the run with the daemon, and always unregisters via `defer` on exit (using an `exitCodeError` rather than `os.Exit` so defers run).
4. **Staggered `watchBoundPort`:** Polls live listeners belonging to the child `PID` or `PGID` at staggered cumulative delays **`1.5s`, `5s`, and `11s`** (`1500ms`, `+3500ms`, `+6000ms`), canceling immediately if the child exits:
   - If the expected slot port binds, stops silently.
   - If another port binds without the expected port (e.g., hardcoded `vite.config.ts`), prints a single warning line to `stderr` and returns.
   - If nothing has bound yet (slow compile like Next.js, Cargo, or Docker Compose), continues to the next tick.

---

## Handshake Ruling Templates

Every message returned to an agent follows three rules: **state the ruling first**, **give exact numbers and ownership**, and **name the safe next command/tool call**.

### Blocked Cross-Project Kill (`guard check`, exit `2`)
> **PORT AUTHORITY — BLOCK.**
> Command refused: `{{command}}` targets PID `{{pid}}` on port `{{port}}`, owned by **`{{owner_name}}`** (`{{owner_branch}}`, range `{{owner_range}}`, `{{framework}}`).
> Do not kill another project's session. Call `stop_ports("{{caller_path}}")` or run `port-authority stop`.

### Contested Launch Warning (`guard check`, exit `0` + `additionalContext`)
> **PORT AUTHORITY — WARN.**
> `{{command}}` may bind a contested default port or ignore your assigned port (`{{slot}}={{slot_port}}`).
> Prefer `port-authority run --slot {{slot}} -- {{command}}`.

---

## End-to-End Walkthrough Scenarios

### Scenario 1: Observe-First Repo Reuse
1. Developer already has `checkout-app` running manually on `:5173`.
2. Agent opens `checkout-app`; `SessionStart` exports `PA_PORT_WEB=5173` and tells the model it is already running.
3. Agent calls `claim_ports(project_path="/Users/dev/code/checkout-app", services=["web"])`.
4. Response returns `ports.web = { port: 5173, state: "running", url: "http://localhost:5173" }`. Agent reuses `:5173` without allocating a new block or spawning a duplicate server.

### Scenario 2: Parallel Git Worktree Allocation
1. A second agent opens linked worktree `/Users/dev/code/checkout-app-stripe` (branch `feat/stripe`).
2. Agent calls `claim_ports(project_path="/Users/dev/code/checkout-app-stripe", services=["web", "api"])`.
3. Daemon detects shared `commonRepoRoot`, allocates sibling block `4110–4119`, and returns `web: 4110 (reserved)`, `api: 4111 (reserved)`.
4. Agent launches with `port-authority run --slot web -- npm run dev` (`-- --port 4110 --strictPort` injected automatically).

### Scenario 3: Blocked Destructive Kill vs. Harmless Command
1. Agent attempts `lsof -i tcp:5185 -t | xargs kill -9` targeting another project.
2. `guard check` hits the 2s warm cache, detects foreign ownership, prints `PORT AUTHORITY — BLOCK.` to `stderr`, and exits `2`.
3. By contrast, `git commit -m "kill stale session on localhost:5185"` and `ssh -p 2222 host 'pkill foo'` are ignored by the semantic parser and exit `0`.

### Scenario 4: Scoped Stop on Observed Repo with Ephemeral Helpers
1. An unleased observed repo listens on `web` (`:5174`), `api` (`:8410`), and ephemeral helper sockets (`port-57581`, `port-57921`).
2. Project-wide `stop_ports(project_path)` skips `>= 49152` unverified `port-*` sockets while stopping `web`/`api`.
3. Passing `slot: "port-57581"` explicitly still targets that socket when intentionally requested.

---

## Edge Cases & Failure Modes

| Edge Case | Handling Strategy |
| --- | --- |
| **Daemon not running** | CLI and MCP calls auto-start the daemon via `EnsureDaemon` (passing `--data-dir` when `PA_DATA_DIR` is set). `guard check` fails open by default (`PA_GUARD_FAIL_CLOSED=1` overrides). |
| **Version skew after app upgrade** | `EnsureDaemon` compares `/api/health` `version` against the binary version, calls `POST /api/daemon/shutdown` (with `SIGTERM` fallback), waits for exit, and restarts cleanly. |
| **Slow cold-start framework (>1.5s)** | `watchBoundPort` retries at `1.5s`, `5s`, and `11s` before giving up silently. |
| **Hardcoded port in `vite.config.ts`** | `watchBoundPort` emits a single `stderr` warning if the child binds a different port than assigned; discovery annotates the slot with an inline `driftNote`. |
| **Multi-PID listener on one port** | Discovery deduplicates by `Port` within each project/worktree (preferring named slots over `port-*`, specific framework over raw binary name, then smallest PID). |
| **Recycled PID after crash** | `managed_runs.proc_started_at` is verified against `internal/procstart.StartTime(pid)` before signalling. |
| **Range exhaustion** | All 82 clean blocks in `4100–4999` are tracked; deleted linked worktrees are reclaimed eagerly on reconcile. Remaining exhaustion returns an error naming idle primary leases eligible for `port-authority release`. |
