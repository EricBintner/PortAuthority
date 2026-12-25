import Foundation

struct DaemonHealth: Decodable, Sendable {
    let ok: Bool?
    let version: String?
    let uptimeSeconds: Int64?
    let storePath: String?
    let listenerCount: Int?
    let leaseCount: Int?
    let activeCount: Int?
    let warningCount: Int?
    let daemonPid: Int?

    var isOK: Bool { ok ?? false }
}

struct AuthorityConfigSnapshot: Decodable, Sendable {
    let daemonHost: String?
    let daemonPort: Int?
    let guardMode: String?
    let launchGuardMode: String?
}

struct LiveListenerSnapshot: Decodable, Sendable {
    let port: Int?
    let `protocol`: String?
    let bindAddress: String?
    let bindAddresses: [String]?
    let pid: Int?
    let pgid: Int?
    let command: String?
    let args: String?
    let framework: String?
    let cwd: String?
    let inferredProjectPath: String?
    let inferredProjectName: String?
    let ownerLeaseId: String?
    let slotName: String?
    let policy: String?
    let startedAt: String?
}

struct SlotViewSnapshot: Decodable, Sendable {
    let name: String?
    let offset: Int?
    let port: Int?
    let status: String?
    let url: String?
    let listener: LiveListenerSnapshot?
    let squattedBy: String?
    let driftNote: String?
    let description: String?
    let pinned: Bool?
}

struct ProjectLeaseSnapshot: Decodable, Sendable {
    let id: String?
    let name: String?
    let repoRoot: String?
    let worktreePath: String?
    let branch: String?
    let leaseType: String?
    let parentLeaseId: String?
    let rangeStart: Int?
    let rangeEnd: Int?
    let rangeSize: Int?
    let locked: Bool?
    let origin: String?
    let lastBoundAt: String?
}

struct ProjectGroupSnapshot: Decodable, Sendable {
    let lease: ProjectLeaseSnapshot?
    let status: String?
    let origin: String?
    let liveCount: Int?
    let slots: [SlotViewSnapshot]?
    let children: [ProjectGroupSnapshot]?
}

struct DriftAlertSnapshot: Decodable, Sendable {
    let id: String?
    let kind: String?
    let severity: String?
    let port: Int?
    let pid: Int?
    let detectedProjectPath: String?
    let detectedProjectName: String?
    let expectedLeaseId: String?
    let expectedRange: String?
    let message: String?
    let detectedAt: String?
}

struct ServiceGroupSnapshot: Decodable, Sendable {
    let key: String?
    let name: String?
    let category: String?
    let listeners: [LiveListenerSnapshot]?
}

struct AgentInstallStatusPayload: Decodable, Sendable {
    let agent: String?
    let installed: Bool?
    let mcpConfigured: Bool?
    let hooksConfigured: Bool?
    let binaryPath: String?
    let details: String?
}

struct StateSnapshot: Decodable, Sendable {
    let updatedAt: String?
    let health: DaemonHealth?
    let activeProjects: [ProjectGroupSnapshot]?
    let idleProjects: [ProjectGroupSnapshot]?
    let conflicts: [DriftAlertSnapshot]?
    let alerts: [DriftAlertSnapshot]?
    let services: [ServiceGroupSnapshot]?
    let otherListeners: [LiveListenerSnapshot]?
    let guardActive: Bool?
    let agents: [AgentInstallStatusPayload]?
    let config: AuthorityConfigSnapshot?
}

struct WebEnableResponse: Decodable, Sendable {
    let ok: Bool?
    let url: String?
    let addr: String?
}
