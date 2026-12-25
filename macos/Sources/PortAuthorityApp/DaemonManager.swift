import Foundation

@MainActor
final class DaemonManager {
    let host: String
    let port: Int
    let useTCP: Bool
    private let shouldStartWebAtBoot: Bool

    var baseURL: URL {
        URL(string: "http://\(host):\(port)")!
    }

    var browserURL: URL {
        var components = URLComponents(string: "http://\(host):\(port)/")!
        if let token = readDashboardToken() {
            components.queryItems = [URLQueryItem(name: "token", value: token)]
        }
        return components.url ?? baseURL
    }

    var dataDir: URL {
        let env = ProcessInfo.processInfo.environment
        if let override = env["PA_DATA_DIR"], !override.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            return URL(fileURLWithPath: override)
        }
        if let xdg = env["XDG_DATA_HOME"], !xdg.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            return URL(fileURLWithPath: xdg).appendingPathComponent("port-authority")
        }
        return URL(fileURLWithPath: NSHomeDirectory())
            .appendingPathComponent(".local/share/port-authority")
    }

    var socketURL: URL {
        dataDir.appendingPathComponent("daemon.sock")
    }

    var tokenURL: URL {
        dataDir.appendingPathComponent("dashboard.token")
    }

    var bundleVersion: String {
        (Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String)?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
    }

    var onStatusUpdate: ((Int, Int, Bool) -> Void)?
    var onStateUpdate: ((StateSnapshot?) -> Void)?
    var onClaudeStatusUpdate: ((Bool) -> Void)?

    private(set) var lastSnapshot: StateSnapshot?
    private(set) var isOnline = false
    private(set) var claudeStatus: AgentInstallStatusPayload?

    private var childProcess: Process?
    private var pollTimer: Timer?
    private let session: URLSession
    private let requestQueue = DispatchQueue(label: "com.portauthority.daemon-client", qos: .userInitiated, attributes: .concurrent)
    private var restartedForVersion: String?
    private var isRestarting = false

    init() {
        let env = ProcessInfo.processInfo.environment
        let envHost = env["PA_DAEMON_HOST"]?.trimmingCharacters(in: .whitespacesAndNewlines)
        let envPort = env["PA_DAEMON_PORT"]?.trimmingCharacters(in: .whitespacesAndNewlines)
        let envWeb = env["PA_DAEMON_WEB"]?.trimmingCharacters(in: .whitespacesAndNewlines)

        let hasExplicitHost = (envHost?.isEmpty == false)
        let hasExplicitPort = (envPort?.isEmpty == false)

        self.useTCP = hasExplicitHost || hasExplicitPort
        self.shouldStartWebAtBoot = hasExplicitPort || envWeb == "1"
        self.host = hasExplicitHost ? envHost! : "127.0.0.1"
        if let raw = envPort, let parsed = Int(raw) {
            self.port = parsed
        } else {
            self.port = 4040
        }

        let cfg = URLSessionConfiguration.ephemeral
        cfg.timeoutIntervalForRequest = 2.0
        cfg.timeoutIntervalForResource = 2.5
        self.session = URLSession(configuration: cfg)
    }

    func readDashboardToken() -> String? {
        guard let raw = try? String(contentsOf: tokenURL, encoding: .utf8) else {
            return nil
        }
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    func locateBinary() -> URL? {
        let fm = FileManager.default
        if let exeURL = Bundle.main.executableURL {
            let macOSDir = exeURL.deletingLastPathComponent()
            for name in ["port-authority", "pa"] {
                let sibling = macOSDir.appendingPathComponent(name)
                if fm.isExecutableFile(atPath: sibling.path) {
                    return sibling
                }
            }
        }
        let cwd = URL(fileURLWithPath: fm.currentDirectoryPath)
        for rel in ["bin/port-authority", "bin/pa"] {
            let candidate = cwd.appendingPathComponent(rel)
            if fm.isExecutableFile(atPath: candidate.path) {
                return candidate
            }
        }
        let candidates = [
            "/usr/local/bin/port-authority",
            "/opt/homebrew/bin/port-authority",
            "\(NSHomeDirectory())/.local/bin/port-authority",
            "/usr/local/bin/pa",
            "/opt/homebrew/bin/pa",
            "\(NSHomeDirectory())/.local/bin/pa",
        ]
        for path in candidates where fm.isExecutableFile(atPath: path) {
            return URL(fileURLWithPath: path)
        }
        return nil
    }

    func ensureRunning(completion: @escaping @MainActor (Bool) -> Void) {
        checkHealth { [weak self] health in
            guard let self = self else { return }
            if let health = health, health.isOK {
                if self.isVersionMismatched(health), self.restartedForVersion != health.version, !self.isRestarting {
                    self.restartedForVersion = health.version
                    NSLog("PortAuthority: daemon version \(health.version ?? "unknown") != bundle \(self.bundleVersion); restarting")
                    self.restart(completion: completion)
                    return
                }
                self.isOnline = true
                self.onStatusUpdate?(health.activeCount ?? 0, health.warningCount ?? 0, true)
                self.refreshClaudeStatus()
                self.fetchState(refresh: false) { _ in }
                completion(true)
                return
            }
            self.launchBundledDaemon()
            self.waitForReady(retries: 25) { [weak self] ready in
                guard let self = self else { return }
                if ready {
                    self.refreshClaudeStatus()
                    self.fetchState(refresh: false) { _ in }
                }
                completion(ready)
            }
        }
    }

    func restart(completion: @escaping @MainActor (Bool) -> Void) {
        guard !isRestarting else {
            completion(false)
            return
        }
        isRestarting = true
        requestShutdown { [weak self] in
            guard let self = self else { return }
            self.stopOwnedDaemon()
            self.waitForDown(retries: 10) { [weak self] in
                guard let self = self else { return }
                self.launchBundledDaemon()
                self.waitForReady(retries: 25) { [weak self] ready in
                    guard let self = self else { return }
                    self.isRestarting = false
                    if ready {
                        self.refreshClaudeStatus()
                        self.fetchState(refresh: true) { _ in }
                    }
                    completion(ready)
                }
            }
        }
    }

    func startPolling() {
        stopPolling()
        pollTimer = Timer.scheduledTimer(withTimeInterval: 3.0, repeats: true) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.refreshStatus()
            }
        }
        refreshStatus()
    }

    func stopPolling() {
        pollTimer?.invalidate()
        pollTimer = nil
    }

    func refreshStatus() {
        fetchState(refresh: false) { _ in }
    }

    func checkHealth(completion: @escaping @MainActor (DaemonHealth?) -> Void) {
        performRequest(method: "GET", path: "/api/health") { result in
            let health: DaemonHealth?
            if case .success(let (status, data)) = result, status == 200 {
                health = try? JSONDecoder().decode(DaemonHealth.self, from: data)
            } else {
                health = nil
            }
            Task { @MainActor in
                completion(health)
            }
        }
    }

    func fetchState(refresh: Bool, completion: @escaping @MainActor (StateSnapshot?) -> Void) {
        let path = refresh ? "/api/state?refresh=1" : "/api/state"
        performRequest(method: "GET", path: path) { [weak self] result in
            let snapshot: StateSnapshot?
            if case .success(let (status, data)) = result, status == 200 {
                snapshot = try? JSONDecoder().decode(StateSnapshot.self, from: data)
            } else {
                snapshot = nil
            }
            Task { @MainActor [weak self] in
                guard let self = self else {
                    completion(snapshot)
                    return
                }
                if let snap = snapshot {
                    if let health = snap.health,
                       self.isVersionMismatched(health),
                       self.restartedForVersion != health.version,
                       !self.isRestarting {
                        self.restartedForVersion = health.version
                        NSLog("PortAuthority: daemon version \(health.version ?? "unknown") != bundle \(self.bundleVersion); restarting")
                        self.restart { _ in }
                        completion(snap)
                        return
                    }
                    self.lastSnapshot = snap
                    self.isOnline = true
                    if let claude = snap.agents?.first(where: { $0.agent == "claude-code" }) {
                        self.claudeStatus = claude
                        let connected = (claude.mcpConfigured ?? false) || (claude.hooksConfigured ?? false) || (claude.installed ?? false)
                        self.onClaudeStatusUpdate?(connected)
                    }
                    let counts = Self.badgeCounts(for: snap)
                    self.onStatusUpdate?(counts.active, counts.warnings, true)
                    self.onStateUpdate?(snap)
                } else {
                    self.isOnline = false
                    self.onStatusUpdate?(0, 0, false)
                    self.onStateUpdate?(nil)
                }
                completion(snapshot)
            }
        }
    }

    func refreshClaudeStatus() {
        performRequest(method: "GET", path: "/api/agents/status") { [weak self] result in
            guard case .success(let (status, data)) = result,
                  status == 200,
                  let statuses = try? JSONDecoder().decode([AgentInstallStatusPayload].self, from: data)
            else {
                return
            }
            let claude = statuses.first(where: { $0.agent == "claude-code" })
            let connected = claude.map { ($0.mcpConfigured ?? false) || ($0.hooksConfigured ?? false) || ($0.installed ?? false) } ?? false
            Task { @MainActor [weak self] in
                self?.claudeStatus = claude
                self?.onClaudeStatusUpdate?(connected)
            }
        }
    }

    func stopProject(projectPath: String, leaseID: String?, slot: String?, completion: @escaping @MainActor (Bool, String?) -> Void) {
        var payload: [String: String] = ["actor": "user"]
        if !projectPath.isEmpty {
            payload["project_path"] = projectPath
        }
        if let leaseID = leaseID, !leaseID.isEmpty {
            payload["lease_id"] = leaseID
        }
        if let slot = slot, !slot.isEmpty {
            payload["slot"] = slot
        }
        let body = (try? JSONSerialization.data(withJSONObject: payload)) ?? Data("{}".utf8)
        performRequest(method: "POST", path: "/api/projects/stop", body: body) { result in
            let outcome = Self.parseMutationResult(result, fallbackError: "Could not stop project process.")
            Task { @MainActor in
                completion(outcome.ok, outcome.error)
            }
        }
    }

    func releaseProject(leaseID: String, completion: @escaping @MainActor (Bool, String?) -> Void) {
        var allowed = CharacterSet.urlPathAllowed
        allowed.remove(charactersIn: "/")
        let encoded = leaseID.addingPercentEncoding(withAllowedCharacters: allowed) ?? leaseID
        performRequest(method: "POST", path: "/api/projects/\(encoded)/release", body: Data("{}".utf8)) { result in
            let outcome = Self.parseMutationResult(result, fallbackError: "Could not release port reservation.")
            Task { @MainActor in
                completion(outcome.ok, outcome.error)
            }
        }
    }

    func setGuardMode(_ mode: String, completion: @escaping @MainActor (Bool) -> Void) {
        let body = (try? JSONSerialization.data(withJSONObject: ["guardMode": mode])) ?? Data("{}".utf8)
        performRequest(method: "PATCH", path: "/api/config", body: body) { result in
            let ok: Bool
            if case .success(let (status, _)) = result, (200..<300).contains(status) {
                ok = true
            } else {
                ok = false
            }
            Task { @MainActor in
                completion(ok)
            }
        }
    }

    func enableWebDashboard(completion: @escaping @MainActor (URL?) -> Void) {
        if useTCP {
            completion(browserURL)
            return
        }
        performRequest(method: "POST", path: "/api/web/enable", body: Data("{}".utf8)) { [weak self] result in
            if case .success(let (status, data)) = result,
               (200..<300).contains(status),
               let payload = try? JSONDecoder().decode(WebEnableResponse.self, from: data),
               let rawURL = payload.url?.trimmingCharacters(in: .whitespacesAndNewlines),
               let url = URL(string: rawURL), !rawURL.isEmpty {
                Task { @MainActor in
                    completion(url)
                }
                return
            }

            Task { @MainActor [weak self] in
                guard let self = self else {
                    completion(nil)
                    return
                }
                guard let binary = self.locateBinary() else {
                    completion(self.browserURL)
                    return
                }
                let fallbackURL = self.browserURL
                self.requestQueue.async {
                    let resolved = Self.runOpenPrintURL(binaryURL: binary) ?? fallbackURL
                    Task { @MainActor in
                        completion(resolved)
                    }
                }
            }
        }
    }

    func requestShutdown(completion: @escaping @MainActor () -> Void) {
        performRequest(method: "POST", path: "/api/daemon/shutdown", body: Data("{}".utf8)) { _ in
            Task { @MainActor in
                completion()
            }
        }
    }

    func stopOwnedDaemon() {
        guard let proc = childProcess, proc.isRunning else {
            childProcess = nil
            return
        }
        proc.terminate()
        childProcess = nil
    }

    nonisolated static func liveSlotCount(for snapshot: StateSnapshot) -> Int {
        func countGroup(_ group: ProjectGroupSnapshot) -> Int {
            let own = (group.slots ?? []).reduce(0) { total, slot in
                let isLive = (slot.status ?? "") == "live" && (slot.port ?? 0) > 0
                return total + (isLive ? 1 : 0)
            }
            let nested = (group.children ?? []).reduce(0) { $0 + countGroup($1) }
            return own + nested
        }
        return (snapshot.activeProjects ?? []).reduce(0) { $0 + countGroup($1) }
    }

    nonisolated static func badgeCounts(for snapshot: StateSnapshot) -> (active: Int, warnings: Int) {
        let active = liveSlotCount(for: snapshot)
        let conflictCount = (snapshot.conflicts ?? []).count
        let guardActive = snapshot.guardActive ?? (snapshot.config?.guardMode != "off")
        let warnings = conflictCount + (guardActive ? 0 : 1)
        return (active: active, warnings: warnings)
    }

    private func isVersionMismatched(_ health: DaemonHealth) -> Bool {
        let expected = bundleVersion
        guard !expected.isEmpty,
              let actual = health.version?.trimmingCharacters(in: .whitespacesAndNewlines),
              !actual.isEmpty
        else {
            return false
        }
        return actual != expected
    }

    private func performRequest(
        method: String,
        path: String,
        body: Data? = nil,
        completion: @escaping @Sendable (Result<(Int, Data), Error>) -> Void
    ) {
        if !useTCP {
            let sockPath = socketURL.path
            requestQueue.async {
                let client = UnixSocketHTTPClient(socketPath: sockPath, timeoutSeconds: 2)
                do {
                    let resp = try client.request(method: method, path: path, body: body)
                    completion(.success((resp.statusCode, resp.body)))
                } catch {
                    completion(.failure(error))
                }
            }
            return
        }

        let normalizedPath = path.hasPrefix("/") ? path : "/\(path)"
        guard let url = URL(string: "http://\(host):\(port)\(normalizedPath)") else {
            completion(.failure(URLError(.badURL)))
            return
        }

        var req = URLRequest(url: url)
        req.httpMethod = method
        if let token = readDashboardToken() {
            req.setValue(token, forHTTPHeaderField: "X-PA-Token")
        }
        if let body = body {
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = body
        } else if method == "POST" || method == "PATCH" || method == "PUT" {
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = Data("{}".utf8)
        }

        session.dataTask(with: req) { data, response, error in
            if let error = error {
                completion(.failure(error))
                return
            }
            guard let http = response as? HTTPURLResponse else {
                completion(.failure(URLError(.badServerResponse)))
                return
            }
            completion(.success((http.statusCode, data ?? Data())))
        }.resume()
    }

    nonisolated private static func parseMutationResult(_ result: Result<(Int, Data), Error>, fallbackError: String) -> (ok: Bool, error: String?) {
        switch result {
        case .success(let (status, data)):
            if (200..<300).contains(status) {
                return (true, nil)
            }
            if let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
               let msg = obj["error"] as? String,
               !msg.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                return (false, msg)
            }
            let text = String(data: data, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            return (false, text.isEmpty ? "\(fallbackError) (HTTP \(status))" : text)
        case .failure(let error):
            return (false, error.localizedDescription)
        }
    }

    nonisolated private static func runOpenPrintURL(binaryURL: URL) -> URL? {
        let proc = Process()
        let outPipe = Pipe()
        proc.executableURL = binaryURL
        proc.arguments = ["open", "--print-url", "--no-open"]
        proc.standardOutput = outPipe
        proc.standardError = FileHandle.nullDevice
        do {
            try proc.run()
            let data = outPipe.fileHandleForReading.readDataToEndOfFile()
            proc.waitUntilExit()
            guard proc.terminationStatus == 0,
                  let output = String(data: data, encoding: .utf8)
            else {
                return nil
            }
            for line in output.components(separatedBy: .newlines) {
                let trimmed = line.trimmingCharacters(in: .whitespacesAndNewlines)
                if !trimmed.isEmpty, let url = URL(string: trimmed) {
                    return url
                }
            }
            return nil
        } catch {
            return nil
        }
    }

    private func launchBundledDaemon() {
        guard childProcess?.isRunning != true else { return }
        guard let binary = locateBinary() else {
            NSLog("PortAuthority: could not locate 'port-authority' binary")
            return
        }
        let proc = Process()
        proc.executableURL = binary
        if shouldStartWebAtBoot {
            proc.arguments = ["daemon", "--web", "--host", host, "--port", "\(port)"]
        } else {
            proc.arguments = ["daemon"]
        }
        proc.standardOutput = FileHandle.nullDevice
        proc.standardError = FileHandle.nullDevice
        proc.terminationHandler = { [weak self] _ in
            Task { @MainActor [weak self] in
                if self?.childProcess === proc {
                    self?.childProcess = nil
                }
            }
        }
        do {
            try proc.run()
            self.childProcess = proc
        } catch {
            NSLog("PortAuthority: failed to launch daemon: \(error)")
        }
    }

    private func waitForDown(retries: Int, completion: @escaping @MainActor () -> Void) {
        if retries <= 0 {
            completion()
            return
        }
        checkHealth { [weak self] health in
            if health == nil {
                completion()
                return
            }
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.15) {
                Task { @MainActor [weak self] in
                    self?.waitForDown(retries: retries - 1, completion: completion)
                }
            }
        }
    }

    private func waitForReady(retries: Int, completion: @escaping @MainActor (Bool) -> Void) {
        if retries <= 0 {
            completion(false)
            return
        }
        checkHealth { [weak self] health in
            guard let self = self else {
                completion(false)
                return
            }
            if let h = health, h.isOK {
                self.isOnline = true
                self.onStatusUpdate?(h.activeCount ?? 0, h.warningCount ?? 0, true)
                completion(true)
                return
            }
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.15) { [weak self] in
                Task { @MainActor [weak self] in
                    self?.waitForReady(retries: retries - 1, completion: completion)
                }
            }
        }
    }
}
