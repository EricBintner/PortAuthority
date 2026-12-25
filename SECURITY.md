# Security Policy

## Supported Versions

| Version | Supported |
| ------- | --------- |
| `0.2.x` | Yes       |
| `< 0.2` | No        |

Security fixes are released on the latest `0.2.x` release.

## Local Security Model

Port Authority is a single-user, localhost developer tool. Its security boundary is designed to minimize local attack surface and prevent accidental cross-project disruption:

- **Private data directory (`0700`):** On Unix, the state directory (SQLite database, socket, and token files) is created with mode `0700`, and pre-existing directories are tightened to `0700` on open.
- **UDS-first transport with zero TCP ports at rest:** On Unix, the daemon listens on a mode-`0600` Unix domain socket (`daemon.sock`) owned by the current user and binds **no TCP ports** unless you explicitly opt into the web dashboard (`port-authority open` or `port-authority daemon --web`).
- **Opt-in TCP dashboard hardening:** When the loopback web dashboard is enabled, it binds to `127.0.0.1` by default (never `0.0.0.0` unless `--allow-remote` is explicitly passed) and enforces:
  - A per-launch random bearer token stored in mode-`0600` `dashboard.token`.
  - Exchanging `?token=<value>` on `GET /` sets an `HttpOnly; SameSite=Strict` session cookie (`pa_session`) scoped to `/` and redirects (`303`) to strip `token` from the browser URL and history.
  - `Host` header validation restricted to loopback addresses on all TCP routes (DNS-rebinding defense).
  - Defensive browser security headers on web dashboard responses: `Content-Security-Policy: default-src 'self'; frame-ancestors 'none'`, `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, and `Referrer-Policy: no-referrer`.
  - Exact loopback `Origin` and `Sec-Fetch-Site` (`same-origin` or `none`) enforcement on `/api/*` requests.
  - `Content-Type: application/json` enforcement on mutating API routes (`POST`, `PATCH`, `PUT`, and non-empty `DELETE`) to block simple cross-site form requests.
  - No HTTP endpoints for modifying agent configs or installing MCP/hooks—agent setup is strictly a local CLI operation.
- **Guardrails, not a sandbox:** `port-authority guard check` uses a semantic shell parser to catch accidental destructive commands by cooperative AI coding agents (for example, `kill -9` or `lsof` kills targeting another project's port). It is **not** a security boundary or sandbox against malicious, adversarial, or untrusted code execution.

For deeper design details, see [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) and [docs/HANDSHAKE_PROTOCOL.md](docs/HANDSHAKE_PROTOCOL.md).

## Reporting a Vulnerability

Please do **not** report security vulnerabilities in public GitHub issues or pull requests.

Report privately via **GitHub Security Advisories**:

- Open a private advisory at [github.com/EricBintner/PortAuthority/security/advisories/new](https://github.com/EricBintner/PortAuthority/security/advisories/new) (or via the repository's **Security** tab).

Include as much of the following as practical:

- Affected version and OS/architecture
- Steps to reproduce or a minimal proof of concept
- Impact assessment (e.g., local privilege boundary, CSRF/origin bypass, unintended process termination)
- Any suggested mitigation

You can expect an acknowledgement within 72 hours and a coordinated status update as a fix is prepared.
