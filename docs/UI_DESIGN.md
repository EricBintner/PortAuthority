# UI Design: Dual Surface (`v0.2.0` Native `NSMenu` + Opt-In Web Dashboard)

Most port monitors display a flat table of PIDs, TCP ports, and cryptic binary names (`node`, `python3`, `ruby`). That forces the developer to mentally map `:4101` back to a repo, a branch, and an agent session.

Because the Port Authority daemon maintains the authoritative lease table **and** groups live listeners by project without allocating blocks unnecessarily, `v0.2.0` ships a **calm, dual-surface UI**:

1. **Primary macOS Surface — Direction A: Pure Native `NSMenu`** (zero `WKWebView`, zero `WebKit` linkage, 0ms open latency, talks directly over the `0600` `daemon.sock` Unix domain socket).
2. **Opt-In Browser Surface — Embedded Web Dashboard** (`port-authority open` or `daemon --web`, zero TCP ports bound at rest on Unix until opened).

---

## Design Philosophy

1. **Calm by default, no nag wall:** Observing an unleased dev server inside a git repo is normal — it appears quietly under **Live** / **Active**, never as an amber alarm. Only real **`CROSS_PROJECT_SQUAT`** and **`SPLIT_BIND_CONFLICT`** collisions surface under **Conflicts**.
2. **Project-first, not PID-first:** The unit of mental context is `checkout-app [feat/stripe]`, not `PID 48210`. Linked worktrees attach cleanly under their parent repo.
3. **Inline drift notes, not duplicate cards:** When a server drifts off its expected default (e.g., Vite bumped from `:5173` to `:5174`), a quiet inline note (`drifted from :5173`) sits on the slot row instead of raising a second alert block.
4. **Local infrastructure stays quiet:** `Ollama`, `LM Studio`, `Redis`, `Postgres`, `Docker`, `OrbStack`, and `Claude Code Router` live under a collapsed **Services** section with zero warning styling.
5. **Safe, native-only configuration mutations:** Agent config edits (Claude Code MCP + hooks) never run over HTTP or webview bridges — they run through the CLI or the native Swift diff preview `NSAlert` sheet.

---

## Primary Surface: Direction A — Pure Native `NSMenu`

The macOS menu-bar app (`macos/Sources/PortAuthorityApp/`) drops `WKWebView` and `NSPopover` completely in favor of a pure AppKit `NSStatusItem` + `NSMenu` (`minimumWidth = 304`, `autoenablesItems = false`).

### Why Direction A Won
- **Zero open latency:** `menuWillOpen(_:)` renders synchronously from the cached `StateSnapshot` (0ms), then fires `fetchState(refresh: true)` and `refreshClaudeStatus()` to update in place while open.
- **Zero `WebKit` footprint:** No `WKWebView` helper processes, smaller binary, zero web-engine memory overhead.
- **Native macOS UX:** Built-in vibrancy, keyboard navigation, and VoiceOver support out of the box.
- **UDS-first transport:** Uses `UnixSocketHTTPClient` (`AF_UNIX`, `SO_NOSIGPIPE`, 2s timeouts) over `<dataDir>/daemon.sock` (`0600`) — no TCP port required at rest.

### Menu-Bar Badge Rules
| State | Text | Tint |
| --- | --- | --- |
| Daemon offline | ` !` | `.systemRed` |
| Active conflicts **or** kill guard off (`warningCount > 0`) | ` <active>•` (or ` •` if 0) | `.systemOrange` |
| Healthy with live project slots | ` <active>` | Default (`nil`) |
| Healthy, zero live project slots | *(empty)* | Default (`nil`) |

### `NSMenu` Layout (`~304px`)

```text
┌──────────────────────────────────────────────┐
│ Port Authority — MCP · Guard On              │  (Status header; disabled)
├──────────────────────────────────────────────┤
│ ⚠ Conflict: :5185 (split bind)            ▸  │  (ONLY when conflicts exist;
│                                              │   submenu shows details + Copy)
├──────────────────────────────────────────────┤
│ Live (3)                                     │  (Section header; disabled)
│ checkout-app                           :4100 │  (Click opens localhost:4100;
│   [feat/stripe] / api                  :4111 │   submenu has Open, Copy URL,
│ docs-site  drifted from :5173          :5174 │   Stop slot, Stop All, Reveal)
├──────────────────────────────────────────────┤
│ Services (4)                              ▸  │  (Collapsed: Ollama, LM Studio,
│ Reserved (2)                              ▸  │   Redis, etc. — click copies URL)
│ Other (1)                                 ▸  │  (Hidden when empty)
├──────────────────────────────────────────────┤
│ ✓ Kill Guard: Blocking                       │  (Toggles PATCH /api/config)
│ Agents · Claude Code                      ▸  │  (Status, Connect/Disconnect
│                                              │   diff sheet, CLI PATH, Copy MCP)
│ Open Web Dashboard…                      ⌘O  │  (Calls POST /api/web/enable)
├──────────────────────────────────────────────┤
│ Launch at Login                              │
│ Check for Updates…                           │
│ Restart Daemon                           ⌘R  │
│ Quit Port Authority                      ⌘Q  │
└──────────────────────────────────────────────┘
```

### Key Native `NSMenu` Details
- **Right-aligned monospaced ports:** Each live row uses `NSAttributedString` with a right-aligned tab stop for `:port` so ports align cleanly down the right edge.
- **Row click & submenu actions:** Clicking a live slot opens `http://localhost:<port>`. Its native submenu provides:
  - `Open http://localhost:<port>`
  - `Copy URL`
  - `Stop <slot> (:<port>)`
  - `Stop All for <project>` *(shown when the project has >1 live slot)*
  - `Reveal Project Folder in Finder`
- **Services submenu:** Lists `<Name> — :<port>` (click copies URL).
- **Reserved submenu:** Lists `<Name> [<branch>] — <start>–<end>` with submenu actions `Copy Range`, `Reveal Folder in Finder`, and `Release Reservation`.
- **Agents · Claude Code submenu:** Shows live install/MCP/hooks status, **`Connect Claude Code…`** / **`Disconnect Claude Code…`** (runs bundled `port-authority install claude --dry-run` via `Process` and displays the exact diff inside a scrollable monospaced `NSAlert` confirmation sheet before applying), `Install 'port-authority' CLI to PATH…`, and `Copy Generic MCP Config`.
- **Background polling:** Lightweight `3s` timer calls `fetchState(refresh: false)` so the menu-bar badge stays current without forcing `lsof` scans while the menu is closed.

---

## Opt-In Browser Surface: Embedded Web Dashboard

When you want the full multi-panel view, open it on demand:
```bash
port-authority open                 # Enables TCP web listener if off, opens browser
port-authority open --print-url     # Prints authenticated http://127.0.0.1:<port>/?token=...
port-authority open --no-open       # Enables listener without launching a browser
port-authority daemon --web         # Starts TCP listener eagerly at daemon boot
```

Clicking **`Open Web Dashboard…`** (`⌘O`) in the native menu calls `POST /api/web/enable` over `daemon.sock`. If `:4040` is occupied (e.g., by `ngrok`), the daemon transparently binds an ephemeral loopback port (`127.0.0.1:0`), updates `daemonOrigin`, and returns the authenticated `?token=` URL (which sets a `pa_session` `HttpOnly; SameSite=Strict` cookie).

### Sections (Embedded `internal/web/static/`)
Served from the single Go binary (`//go:embed`, zero build step, safe DOM builders with zero `innerHTML`, `>= 12px` font floor, light/dark system theming, SSE live updates via `/api/events`):

| Section | Default State | Contents & Actions |
| --- | --- | --- |
| **Guard-Off Notice** | Hidden when guard on | Subtle inline bar when `guardMode === "off"` with Settings link. |
| **Conflicts** | Hidden when empty | Only real **`CROSS_PROJECT_SQUAT`** and **`SPLIT_BIND_CONFLICT`** collisions, with `Terminate` confirmation modal. |
| **Active** | Expanded | Both **leased** and **observed** repos/worktrees (nested children preserved). Observed groups show quiet `"Observed"` text with `Pin block` (`POST /api/projects/claim`) and `Stop` (`POST /api/projects/stop`). Slot rows show quiet inline `driftNote`. |
| **Services** | Collapsed | Local infra (`Ollama`, `LM Studio`, `Redis`, `Postgres`, `Docker`, etc.) with zero warning styling. |
| **Reserved** | Collapsed | Offline leased blocks sorted by `lastActiveAt`, with lock toggle and `Release`. |
| **Other** | Collapsed (below Reserved) | Remaining non-system, non-repo listeners with `Terminate`. |
| **System ports** | Hidden unless enabled | macOS system noise when "Show ignored system ports" is toggled in Settings. |
| **Activity** | Expanded | Filterable live handshake log (`All`, `Blocked`, `Granted`, `Drift`, `Stopped`; handles `GUARD_FAIL_OPEN`), click-to-expand event details. |

### Modals
- **Reserve:** Claim a new block for a project/worktree path (slots, block size, optional gitignored contract files).
- **Settings:** Pool bounds, block size, kill guardrail (`block`/`warn`/`off`), launch guardrail (`warn`/`block`/`off`), auto-write contracts, show ignored system ports.
- **Agents (Read-Only):** Displays `state.agents` status with copyable `port-authority install claude` / `port-authority uninstall claude` commands and a pointer to menu-bar **Connect Claude Code…**. **Zero** HTTP install/uninstall calls exist.
- **Terminate Confirmation:** Shows exact PID, port, and command line before executing user-initiated `POST /api/ports/{port}/kill`.

---

## Auto-Grouping Rules (Server-Side)

The UI renders pre-grouped data from `GET /api/state` (single source of truth in `internal/discovery/discovery.go`):

1. **Seed leased groups:** Every `ProjectLease` becomes a `ProjectGroup`, with linked `worktree` leases nested under `children[]` of their `parentLeaseId`.
2. **Match live listeners to leased slots:** Match ports inside `[rangeStart, rangeEnd]`. Flag **`CROSS_PROJECT_SQUAT`** if a listener's `cwd` belongs to a different leased project than the port owner.
3. **Detect split-bind conflicts:** Key listeners by `(address family, port)` to detect **`SPLIT_BIND_CONFLICT`** when two distinct processes bind the same port on different address families (e.g., `127.0.0.1` vs `::1`).
4. **Filter container & system noise:** Ignore configured system processes (`ControlCenter`, `rapportd`, `mDNSResponder`, etc.) and return empty project attribution for macOS container CWDs (`/Library/Containers/`, `/Library/Group Containers/`) and `$HOME`/`/`.
5. **Observe without lease:** Unleased listeners inside git repos/worktrees group into **Active** with `origin: "observed"` (zero rows written to SQLite `projects`). Matching local daemons route to **Services** (`ai`, `database`, `container`). Remaining listeners route to **Other**.
6. **Multi-PID same-port deduplication:** When multiple PIDs share a port inside the same observed or drifted worktree (e.g., `uvicorn` + `python3.12`), keep one entry preferring non-`port-*` slot names, then specific framework over binary name, then smallest PID (preserving any `driftNote`).
7. **Inline drift notes:** Listeners belonging to a leased or observed project on a shifted default port (e.g., `:5174` when `:5173` is also live/default) attach a quiet `driftNote` inline on the slot row rather than creating a warning card.
