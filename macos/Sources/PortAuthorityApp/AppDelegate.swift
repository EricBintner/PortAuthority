import AppKit
import Sparkle

private struct CommandResult: Sendable {
    let status: Int32
    let stdout: String
    let stderr: String
}

private final class LiveSlotEntry {
    let projectName: String
    let branch: String?
    let projectPath: String
    let leaseID: String?
    let slotName: String
    let port: Int
    let driftNote: String?
    let groupKey: String

    var urlString: String { "http://localhost:\(port)" }

    init(
        projectName: String,
        branch: String?,
        projectPath: String,
        leaseID: String?,
        slotName: String,
        port: Int,
        driftNote: String?,
        groupKey: String
    ) {
        self.projectName = projectName
        self.branch = branch
        self.projectPath = projectPath
        self.leaseID = leaseID
        self.slotName = slotName
        self.port = port
        self.driftNote = driftNote
        self.groupKey = groupKey
    }
}

private final class ServiceGroupEntry {
    let name: String
    let ports: [Int]

    var portSummary: String {
        ports.map { ":\($0)" }.joined(separator: ", ")
    }

    init(name: String, ports: [Int]) {
        self.name = name
        self.ports = ports
    }
}

private final class ReservedLeaseEntry {
    let leaseID: String
    let name: String
    let branch: String?
    let path: String
    let rangeStart: Int
    let rangeEnd: Int

    var copyRangeText: String { "\(rangeStart)-\(rangeEnd)" }

    init(leaseID: String, name: String, branch: String?, path: String, rangeStart: Int, rangeEnd: Int) {
        self.leaseID = leaseID
        self.name = name
        self.branch = branch
        self.path = path
        self.rangeStart = rangeStart
        self.rangeEnd = rangeEnd
    }
}

private final class ListenerEntry {
    let title: String
    let port: Int
    let cwd: String?

    var urlString: String { "http://localhost:\(port)" }

    init(title: String, port: Int, cwd: String?) {
        self.title = title
        self.port = port
        self.cwd = cwd
    }
}

private final class ConflictEntry {
    let displayTitle: String
    let details: String

    init(displayTitle: String, details: String) {
        self.displayTitle = displayTitle
        self.details = details
    }
}

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate, NSMenuDelegate, SPUUpdaterDelegate {
    private static let menuMinWidth: CGFloat = 356

    private var statusItem: NSStatusItem!
    private var mainMenu: NSMenu!
    private let daemon = DaemonManager()
    private var updaterController: SPUStandardUpdaterController?
    private var lastSnapshot: StateSnapshot?
    private var isOnline = false
    private var isMenuOpen = false
    private var isClaudeConnected = false
    private var claudeStatus: AgentInstallStatusPayload?
    private var lastRenderedSignature = ""
    private var sigtermSource: DispatchSourceSignal?

    func applicationDidFinishLaunching(_ notification: Notification) {
        if Bundle.main.bundleURL.pathExtension == "app", isSparkleConfigured {
            updaterController = SPUStandardUpdaterController(
                startingUpdater: true,
                updaterDelegate: self,
                userDriverDelegate: nil
            )
        }

        setupMenu()
        setupStatusItem()
        setupSignalHandlers()

        daemon.onStatusUpdate = { [weak self] active, warnings, online in
            self?.isOnline = online
            self?.updateBadge(active: active, warnings: warnings, online: online)
        }
        daemon.onStateUpdate = { [weak self] snapshot in
            guard let self = self else { return }
            if let snapshot = snapshot {
                self.lastSnapshot = snapshot
                self.isOnline = true
                let counts = DaemonManager.badgeCounts(for: snapshot)
                self.updateBadge(active: counts.active, warnings: counts.warnings, online: true)
            } else {
                self.isOnline = false
            }
            if self.isMenuOpen {
                self.rebuildMenu(force: false)
            }
        }
        daemon.onClaudeStatusUpdate = { [weak self] connected in
            guard let self = self else { return }
            self.isClaudeConnected = connected
            self.claudeStatus = self.daemon.claudeStatus
            if self.isMenuOpen {
                self.rebuildMenu(force: false)
            }
        }

        rebuildMenu(force: true)

        daemon.ensureRunning { [weak self] _ in
            self?.daemon.startPolling()
        }
    }

    func applicationWillTerminate(_ notification: Notification) {
        sigtermSource?.cancel()
        sigtermSource = nil
        daemon.stopPolling()
        daemon.stopOwnedDaemon()
    }

    private func setupSignalHandlers() {
        signal(SIGTERM, SIG_IGN)
        let source = DispatchSource.makeSignalSource(signal: SIGTERM, queue: .main)
        source.setEventHandler {
            NSApp.terminate(nil)
        }
        source.resume()
        sigtermSource = source
    }

    private func setupMenu() {
        let menu = NSMenu(title: "Port Authority")
        menu.delegate = self
        menu.autoenablesItems = false
        menu.minimumWidth = Self.menuMinWidth
        self.mainMenu = menu
    }

    private func setupStatusItem() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        guard let button = statusItem.button else { return }
        if let img = NSImage(systemSymbolName: "list.bullet.rectangle", accessibilityDescription: "Port Authority") {
            img.isTemplate = true
            button.image = img
        } else {
            button.title = "PA"
        }
        button.imagePosition = .imageLeading
        statusItem.menu = mainMenu
    }

    private func updateBadge(active: Int, warnings: Int, online: Bool) {
        guard let button = statusItem.button else { return }
        if !online {
            button.title = " !"
            button.contentTintColor = .systemRed
            button.toolTip = "Port Authority — daemon offline"
            return
        }
        if warnings > 0 {
            button.title = active > 0 ? " \(active)•" : " •"
            button.contentTintColor = .paWarningIcon
            button.toolTip = "Port Authority — \(active) live port(s), \(warnings) conflict(s) or guard off"
        } else {
            button.title = active > 0 ? " \(active)" : ""
            button.contentTintColor = nil
            button.toolTip = "Port Authority — \(active) live port(s)"
        }
    }

    // MARK: - NSMenuDelegate

    func menuWillOpen(_ menu: NSMenu) {
        guard menu === mainMenu else { return }
        isMenuOpen = true
        rebuildMenu(force: true)
        daemon.refreshClaudeStatus()
        daemon.fetchState(refresh: true) { [weak self] _ in
            guard let self = self, self.isMenuOpen else { return }
            self.rebuildMenu(force: false)
        }
    }

    func menuDidClose(_ menu: NSMenu) {
        guard menu === mainMenu else { return }
        isMenuOpen = false
    }

    // MARK: - Menu Construction

    private func rebuildMenu(force: Bool) {
        let signature = computeMenuSignature()
        if !force && signature == lastRenderedSignature {
            return
        }
        lastRenderedSignature = signature

        mainMenu.removeAllItems()

        let snapshot = lastSnapshot
        let conflicts = snapshot?.conflicts ?? []
        let liveEntries = collectLiveEntries(from: snapshot)
        let projectGroupCount = Set(liveEntries.map(\.groupKey)).count
        let serviceGroups = collectServiceGroups(from: snapshot)
        let reservedEntries = collectReservedEntries(from: snapshot)
        let otherEntries = collectOtherEntries(from: snapshot)
        let guardMode = (snapshot?.config?.guardMode ?? "").lowercased()
        let guardActive = snapshot?.guardActive ?? (guardMode != "off")

        // 1. Status header
        let statusTitle: String
        if !isOnline {
            statusTitle = "Port Authority — Daemon Offline"
        } else if guardActive {
            statusTitle = "Port Authority — MCP · Guard On"
        } else {
            statusTitle = "Port Authority — MCP · Guard Off"
        }
        mainMenu.addItem(makeHeaderItem(statusTitle, tint: isOnline ? nil : .systemRed))

        // 2. Optional Conflicts section (only when non-empty)
        if !conflicts.isEmpty {
            mainMenu.addItem(.separator())
            mainMenu.addItem(makeHeaderItem("Conflicts (\(conflicts.count))", tint: .paWarningText))
            for conflict in conflicts {
                mainMenu.addItem(makeConflictItem(conflict))
            }
        }

        // 3. Live section
        mainMenu.addItem(.separator())
        let liveHeader: String
        if liveEntries.count > 0 && liveEntries.count != projectGroupCount {
            let projectNoun = projectGroupCount == 1 ? "project" : "projects"
            liveHeader = "Live (\(liveEntries.count) · \(projectGroupCount) \(projectNoun))"
        } else {
            liveHeader = "Live (\(liveEntries.count))"
        }
        mainMenu.addItem(makeHeaderItem(liveHeader))
        if liveEntries.isEmpty {
            let emptyItem = NSMenuItem(title: "No live project ports — MCP assigns blocks on demand", action: nil, keyEquivalent: "")
            emptyItem.isEnabled = false
            mainMenu.addItem(emptyItem)
        } else {
            for entry in liveEntries {
                mainMenu.addItem(makeLiveSlotItem(entry))
            }
        }

        // 4. Collapsed submenus: Services, Reserved, Other (when non-empty)
        mainMenu.addItem(.separator())
        mainMenu.addItem(makeServicesMenuItem(serviceGroups))
        mainMenu.addItem(makeReservedMenuItem(reservedEntries))
        if !otherEntries.isEmpty {
            mainMenu.addItem(makeOtherMenuItem(otherEntries))
        }

        // 5. Controls: Guard toggle, Agents · Claude Code, Open Web Dashboard
        mainMenu.addItem(.separator())

        let guardItem = NSMenuItem(title: "Kill Guard: Blocking", action: #selector(toggleGuardMode), keyEquivalent: "")
        guardItem.target = self
        guardItem.state = guardMode == "block" ? .on : .off
        guardItem.isEnabled = isOnline
        mainMenu.addItem(guardItem)

        mainMenu.addItem(makeAgentsMenuItem())

        let webItem = NSMenuItem(title: "Open Web Dashboard…", action: #selector(openWebDashboard), keyEquivalent: "o")
        webItem.target = self
        mainMenu.addItem(webItem)

        // 6. App actions
        mainMenu.addItem(.separator())

        let loginItem = NSMenuItem(title: "Launch at Login", action: #selector(toggleLoginItem), keyEquivalent: "")
        loginItem.target = self
        loginItem.state = LoginItemManager.isEnabled ? .on : .off
        mainMenu.addItem(loginItem)

        let updateItem = NSMenuItem(title: "Check for Updates…", action: #selector(checkForUpdates), keyEquivalent: "")
        updateItem.target = self
        updateItem.isEnabled = (updaterController != nil)
        mainMenu.addItem(updateItem)

        let restartItem = NSMenuItem(title: "Restart Daemon", action: #selector(restartDaemon), keyEquivalent: "r")
        restartItem.target = self
        mainMenu.addItem(restartItem)

        let quitItem = NSMenuItem(title: "Quit Port Authority", action: #selector(quitApp), keyEquivalent: "q")
        quitItem.target = self
        mainMenu.addItem(quitItem)
    }

    private func computeMenuSignature() -> String {
        let snapshot = lastSnapshot
        var parts: [String] = [
            "online=\(isOnline)",
            "guardActive=\(snapshot?.guardActive ?? true)",
            "guardMode=\(snapshot?.config?.guardMode ?? "")",
            "login=\(LoginItemManager.isEnabled)",
            "claude=\(isClaudeConnected):\(claudeStatus?.mcpConfigured ?? false):\(claudeStatus?.hooksConfigured ?? false)",
        ]
        for c in snapshot?.conflicts ?? [] {
            parts.append("c:\(c.id ?? ""):\(c.port ?? 0):\(c.kind ?? ""):\(c.message ?? "")")
        }
        for e in collectLiveEntries(from: snapshot) {
            parts.append("l:\(e.leaseID ?? ""):\(e.projectName):\(e.branch ?? ""):\(e.slotName):\(e.port):\(e.driftNote ?? "")")
        }
        for s in collectServiceGroups(from: snapshot) {
            parts.append("s:\(s.name):\(s.portSummary)")
        }
        for r in collectReservedEntries(from: snapshot) {
            parts.append("r:\(r.leaseID):\(r.name):\(r.branch ?? ""):\(r.rangeStart)-\(r.rangeEnd)")
        }
        for o in collectOtherEntries(from: snapshot) {
            parts.append("o:\(o.title):\(o.port)")
        }
        return parts.joined(separator: "|")
    }

    private func makeHeaderItem(_ title: String, tint: NSColor? = nil) -> NSMenuItem {
        let item = NSMenuItem(title: title, action: nil, keyEquivalent: "")
        item.isEnabled = false
        let color = tint ?? NSColor.secondaryLabelColor
        let attrs: [NSAttributedString.Key: Any] = [
            .font: NSFont.systemFont(ofSize: NSFont.smallSystemFontSize, weight: .semibold),
            .foregroundColor: color,
        ]
        item.attributedTitle = NSAttributedString(string: title, attributes: attrs)
        return item
    }

    private func makeConflictItem(_ alert: DriftAlertSnapshot) -> NSMenuItem {
        let portText = (alert.port ?? 0) > 0 ? ":\(alert.port!)" : ""
        let kind = formatConflictKind(alert.kind)
        let project = (alert.detectedProjectName ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let leftParts = [project, kind].filter { !$0.isEmpty }.joined(separator: " — ")
        let displayTitle = leftParts.isEmpty ? "Port conflict \(portText)" : (portText.isEmpty ? leftParts : "\(leftParts) \(portText)")
        let message = (alert.message ?? "Conflict detected.").trimmingCharacters(in: .whitespacesAndNewlines)

        let item = NSMenuItem(title: displayTitle, action: nil, keyEquivalent: "")
        if let sym = NSImage(systemSymbolName: "exclamationmark.triangle.fill", accessibilityDescription: "Conflict") {
            let cfg = NSImage.SymbolConfiguration(paletteColors: [.paWarningIcon])
            item.image = sym.withSymbolConfiguration(cfg) ?? sym
        }

        let sub = NSMenu(title: displayTitle)
        sub.autoenablesItems = false
        let msgItem = NSMenuItem(title: message, action: nil, keyEquivalent: "")
        msgItem.isEnabled = false
        sub.addItem(msgItem)
        sub.addItem(.separator())

        let copyItem = NSMenuItem(title: "Copy Details", action: #selector(copyConflictDetails(_:)), keyEquivalent: "")
        copyItem.target = self
        copyItem.representedObject = ConflictEntry(displayTitle: displayTitle, details: message)
        sub.addItem(copyItem)

        item.submenu = sub
        return item
    }

    private func makeLiveSlotItem(_ entry: LiveSlotEntry) -> NSMenuItem {
        let item = NSMenuItem(title: "\(entry.projectName) :\(entry.port)", action: #selector(openURLAction(_:)), keyEquivalent: "")
        item.isEnabled = true
        item.target = self
        item.representedObject = entry
        item.submenu = nil

        let rowView = LiveSlotMenuRowView(
            projectName: entry.projectName,
            slotName: entry.slotName,
            branch: entry.branch,
            port: entry.port,
            projectPath: entry.projectPath,
            driftNote: entry.driftNote,
            onOpen: { [weak self] in
                self?.openURL(entry.urlString)
            },
            onCopy: { [weak self] in
                self?.copyToPasteboard(entry.urlString)
            },
            onReveal: { [weak self] in
                self?.revealFolder(entry.projectPath)
            },
            onStop: { [weak self] in
                self?.stopSlot(entry)
            }
        )
        item.view = rowView
        return item
    }

    private func makeServicesMenuItem(_ groups: [ServiceGroupEntry]) -> NSMenuItem {
        let item = NSMenuItem(title: "Services (\(groups.count))", action: nil, keyEquivalent: "")
        let sub = NSMenu(title: "Services")
        sub.autoenablesItems = false
        if groups.isEmpty {
            let empty = NSMenuItem(title: "No background services detected", action: nil, keyEquivalent: "")
            empty.isEnabled = false
            sub.addItem(empty)
        } else {
            for group in groups {
                if group.ports.count == 1 {
                    let port = group.ports[0]
                    let urlString = "http://localhost:\(port)"
                    let row = NSMenuItem(title: "\(group.name) — :\(port)", action: #selector(copyURLAction(_:)), keyEquivalent: "")
                    row.target = self
                    row.representedObject = urlString
                    row.toolTip = "Click to copy \(urlString)"
                    sub.addItem(row)
                } else {
                    let row = NSMenuItem(title: "\(group.name) — \(group.portSummary)", action: nil, keyEquivalent: "")
                    let rowSub = NSMenu(title: group.name)
                    rowSub.autoenablesItems = false
                    for port in group.ports {
                        let urlString = "http://localhost:\(port)"
                        let portItem = NSMenuItem(title: "Copy \(urlString)", action: #selector(copyURLAction(_:)), keyEquivalent: "")
                        portItem.target = self
                        portItem.representedObject = urlString
                        rowSub.addItem(portItem)
                    }
                    row.submenu = rowSub
                    sub.addItem(row)
                }
            }
        }
        item.submenu = sub
        return item
    }

    private func makeReservedMenuItem(_ entries: [ReservedLeaseEntry]) -> NSMenuItem {
        let item = NSMenuItem(title: "Reserved (\(entries.count))", action: nil, keyEquivalent: "")
        let sub = NSMenu(title: "Reserved")
        sub.autoenablesItems = false
        if entries.isEmpty {
            let empty = NSMenuItem(title: "No reserved port blocks", action: nil, keyEquivalent: "")
            empty.isEnabled = false
            sub.addItem(empty)
        } else {
            for entry in entries {
                let branchSuffix = entry.branch.map { $0.isEmpty ? "" : " [\($0)]" } ?? ""
                let title = "\(entry.name)\(branchSuffix) — \(entry.rangeStart)–\(entry.rangeEnd)"
                let row = NSMenuItem(title: title, action: nil, keyEquivalent: "")

                let rowSub = NSMenu(title: entry.name)
                rowSub.autoenablesItems = false

                let copyItem = NSMenuItem(title: "Copy Range", action: #selector(copyTextAction(_:)), keyEquivalent: "")
                copyItem.target = self
                copyItem.representedObject = entry.copyRangeText
                rowSub.addItem(copyItem)

                let revealItem = NSMenuItem(title: "Reveal Folder in Finder", action: #selector(revealFolderAction(_:)), keyEquivalent: "")
                revealItem.target = self
                revealItem.representedObject = entry.path
                revealItem.isEnabled = !entry.path.isEmpty
                rowSub.addItem(revealItem)

                rowSub.addItem(.separator())

                let releaseItem = NSMenuItem(title: "Release Reservation", action: #selector(releaseReservationAction(_:)), keyEquivalent: "")
                releaseItem.target = self
                releaseItem.representedObject = entry
                releaseItem.isEnabled = !entry.leaseID.isEmpty
                rowSub.addItem(releaseItem)

                row.submenu = rowSub
                sub.addItem(row)
            }
        }
        item.submenu = sub
        return item
    }

    private func makeOtherMenuItem(_ entries: [ListenerEntry]) -> NSMenuItem {
        let item = NSMenuItem(title: "Other (\(entries.count))", action: nil, keyEquivalent: "")
        let sub = NSMenu(title: "Other")
        sub.autoenablesItems = false
        for entry in entries {
            let row = NSMenuItem(title: "\(entry.title) — :\(entry.port)", action: #selector(copyURLAction(_:)), keyEquivalent: "")
            row.target = self
            row.representedObject = entry.urlString

            let rowSub = NSMenu(title: "\(entry.title) :\(entry.port)")
            rowSub.autoenablesItems = false

            let openItem = NSMenuItem(title: "Open \(entry.urlString)", action: #selector(openURLAction(_:)), keyEquivalent: "")
            openItem.target = self
            openItem.representedObject = entry.urlString
            rowSub.addItem(openItem)

            let copyItem = NSMenuItem(title: "Copy URL", action: #selector(copyURLAction(_:)), keyEquivalent: "")
            copyItem.target = self
            copyItem.representedObject = entry.urlString
            rowSub.addItem(copyItem)

            if let cwd = entry.cwd, !cwd.isEmpty {
                let revealItem = NSMenuItem(title: "Reveal Folder in Finder", action: #selector(revealFolderAction(_:)), keyEquivalent: "")
                revealItem.target = self
                revealItem.representedObject = cwd
                rowSub.addItem(revealItem)
            }

            row.submenu = rowSub
            sub.addItem(row)
        }
        item.submenu = sub
        return item
    }

    private func makeAgentsMenuItem() -> NSMenuItem {
        let item = NSMenuItem(title: "Agents · Claude Code", action: nil, keyEquivalent: "")
        let sub = NSMenu(title: "Agents · Claude Code")
        sub.autoenablesItems = false

        let statusText: String
        if let st = claudeStatus {
            let mcp = st.mcpConfigured ?? false
            let hooks = st.hooksConfigured ?? false
            if mcp && hooks {
                statusText = "Status: Connected (MCP + Hooks)"
            } else if mcp || hooks || (st.installed ?? false) {
                statusText = "Status: Partially Configured"
            } else {
                statusText = "Status: Not Connected"
            }
        } else {
            statusText = isClaudeConnected ? "Status: Connected" : "Status: Not Connected"
        }
        let statusRow = NSMenuItem(title: statusText, action: nil, keyEquivalent: "")
        statusRow.isEnabled = false
        sub.addItem(statusRow)

        sub.addItem(.separator())

        let claudeTitle = isClaudeConnected ? "Disconnect Claude Code…" : "Connect Claude Code…"
        let claudeItem = NSMenuItem(title: claudeTitle, action: #selector(toggleClaudeIntegration), keyEquivalent: "")
        claudeItem.target = self
        sub.addItem(claudeItem)

        let cliItem = NSMenuItem(title: "Install 'port-authority' CLI to PATH…", action: #selector(installCLI), keyEquivalent: "")
        cliItem.target = self
        sub.addItem(cliItem)

        let mcpItem = NSMenuItem(title: "Copy Generic MCP Config", action: #selector(copyMCPConfig), keyEquivalent: "")
        mcpItem.target = self
        sub.addItem(mcpItem)

        item.submenu = sub
        return item
    }

    // MARK: - Snapshot Flattening

    private func collectLiveEntries(from snapshot: StateSnapshot?) -> [LiveSlotEntry] {
        guard let groups = snapshot?.activeProjects else { return [] }
        var entries: [LiveSlotEntry] = []

        func appendGroup(_ group: ProjectGroupSnapshot, isChild: Bool) {
            let lease = group.lease
            let projectName = (lease?.name ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            let displayProject = projectName.isEmpty ? "Unknown Project" : projectName
            let branch = isChild ? lease?.branch : nil
            let projectPath = lease?.worktreePath ?? lease?.repoRoot ?? ""
            let leaseID = lease?.id
            let groupKey = (leaseID?.isEmpty == false)
                ? leaseID!
                : "\(projectPath)::\(displayProject)::\(branch ?? "")"
            let liveSlots = (group.slots ?? []).filter { ($0.status ?? "") == "live" && ($0.port ?? 0) > 0 }

            for slot in liveSlots {
                let port = slot.port ?? 0
                let slotName = (slot.name ?? "web").trimmingCharacters(in: .whitespacesAndNewlines)
                let drift = slot.driftNote?.trimmingCharacters(in: .whitespacesAndNewlines)
                entries.append(LiveSlotEntry(
                    projectName: displayProject,
                    branch: branch,
                    projectPath: projectPath,
                    leaseID: leaseID,
                    slotName: slotName.isEmpty ? "web" : slotName,
                    port: port,
                    driftNote: (drift?.isEmpty == false) ? drift : nil,
                    groupKey: groupKey
                ))
            }

            for child in group.children ?? [] {
                appendGroup(child, isChild: true)
            }
        }

        for group in groups {
            appendGroup(group, isChild: false)
        }
        return entries
    }

    private func collectServiceGroups(from snapshot: StateSnapshot?) -> [ServiceGroupEntry] {
        var order: [String] = []
        var namesByKey: [String: String] = [:]
        var portsByKey: [String: Set<Int>] = [:]

        for group in snapshot?.services ?? [] {
            let rawName = (group.name ?? group.key ?? "Service").trimmingCharacters(in: .whitespacesAndNewlines)
            let displayName = rawName.isEmpty ? "Service" : rawName
            let groupKey = displayName.lowercased()
            let validPorts = (group.listeners ?? []).compactMap { listener -> Int? in
                guard let port = listener.port, port > 0 else { return nil }
                return port
            }
            guard !validPorts.isEmpty else { continue }

            if portsByKey[groupKey] == nil {
                order.append(groupKey)
                namesByKey[groupKey] = displayName
                portsByKey[groupKey] = Set(validPorts)
            } else {
                portsByKey[groupKey]?.formUnion(validPorts)
            }
        }

        return order.compactMap { key in
            guard let name = namesByKey[key], let ports = portsByKey[key], !ports.isEmpty else {
                return nil
            }
            return ServiceGroupEntry(name: name, ports: ports.sorted())
        }
    }

    private func collectReservedEntries(from snapshot: StateSnapshot?) -> [ReservedLeaseEntry] {
        var entries: [ReservedLeaseEntry] = []

        func appendGroup(_ group: ProjectGroupSnapshot) {
            if let lease = group.lease,
               let start = lease.rangeStart,
               let end = lease.rangeEnd,
               start > 0, end >= start {
                let name = (lease.name ?? "Project").trimmingCharacters(in: .whitespacesAndNewlines)
                let branch = lease.branch
                entries.append(ReservedLeaseEntry(
                    leaseID: lease.id ?? "",
                    name: name.isEmpty ? "Project" : name,
                    branch: (branch?.isEmpty == false) ? branch : nil,
                    path: lease.worktreePath ?? lease.repoRoot ?? "",
                    rangeStart: start,
                    rangeEnd: end
                ))
            }
            for child in group.children ?? [] {
                appendGroup(child)
            }
        }

        for group in snapshot?.idleProjects ?? [] {
            appendGroup(group)
        }
        return entries
    }

    private func collectOtherEntries(from snapshot: StateSnapshot?) -> [ListenerEntry] {
        var entries: [ListenerEntry] = []
        for listener in snapshot?.otherListeners ?? [] {
            guard let port = listener.port, port > 0 else { continue }
            let rawName = [listener.framework, listener.command]
                .compactMap { $0?.trimmingCharacters(in: .whitespacesAndNewlines) }
                .first { !$0.isEmpty } ?? "Listener"
            entries.append(ListenerEntry(title: rawName, port: port, cwd: listener.cwd))
        }
        return entries
    }

    private func formatConflictKind(_ kind: String?) -> String {
        switch kind {
        case "SPLIT_BIND_CONFLICT": return "Split bind"
        case "CROSS_PROJECT_SQUAT": return "Port squat"
        case "PORT_DRIFT": return "Port drift"
        case "CONTESTED_DEFAULT": return "Contested default"
        case "AUTO_INCREMENT_SUSPECTED": return "Auto-increment"
        default: return kind?.replacingOccurrences(of: "_", with: " ").lowercased() ?? "Conflict"
        }
    }

    // MARK: - Actions

    @objc private func openURLAction(_ sender: NSMenuItem) {
        let urlString: String?
        if let entry = sender.representedObject as? LiveSlotEntry {
            urlString = entry.urlString
        } else if let raw = sender.representedObject as? String {
            urlString = raw
        } else {
            urlString = nil
        }
        guard let raw = urlString else { return }
        openURL(raw)
    }

    private func openURL(_ raw: String) {
        guard let url = URL(string: raw) else { return }
        NSWorkspace.shared.open(url)
    }

    @objc private func copyURLAction(_ sender: NSMenuItem) {
        guard let text = sender.representedObject as? String else { return }
        copyToPasteboard(text)
    }

    @objc private func copyTextAction(_ sender: NSMenuItem) {
        guard let text = sender.representedObject as? String else { return }
        copyToPasteboard(text)
    }

    @objc private func copyConflictDetails(_ sender: NSMenuItem) {
        guard let entry = sender.representedObject as? ConflictEntry else { return }
        copyToPasteboard("\(entry.displayTitle)\n\(entry.details)")
    }

    @objc private func revealFolderAction(_ sender: NSMenuItem) {
        guard let path = sender.representedObject as? String else { return }
        revealFolder(path)
    }

    private func revealFolder(_ path: String) {
        guard !path.isEmpty else { return }
        let url = URL(fileURLWithPath: path)
        NSWorkspace.shared.activateFileViewerSelecting([url])
    }

    private func stopSlot(_ entry: LiveSlotEntry) {
        daemon.stopProject(projectPath: entry.projectPath, leaseID: entry.leaseID, slot: entry.slotName) { [weak self] ok, err in
            guard let self = self else { return }
            self.daemon.fetchState(refresh: true) { _ in }
            if !ok {
                self.showAlert(title: "Stop Failed", message: err ?? "Could not stop \(entry.slotName) on :\(entry.port).", style: .warning)
            }
        }
    }

    @objc private func releaseReservationAction(_ sender: NSMenuItem) {
        guard let entry = sender.representedObject as? ReservedLeaseEntry else { return }
        daemon.releaseProject(leaseID: entry.leaseID) { [weak self] ok, err in
            guard let self = self else { return }
            self.daemon.fetchState(refresh: true) { _ in }
            if !ok {
                self.showAlert(title: "Release Failed", message: err ?? "Could not release reservation for \(entry.name).", style: .warning)
            }
        }
    }

    @objc private func toggleGuardMode() {
        let current = (lastSnapshot?.config?.guardMode ?? "").lowercased()
        let next = current == "block" ? "off" : "block"
        daemon.setGuardMode(next) { [weak self] ok in
            guard let self = self else { return }
            if !ok {
                self.showAlert(title: "Update Failed", message: "Could not update Kill Guard mode.", style: .warning)
            }
            self.daemon.fetchState(refresh: true) { _ in }
        }
    }

    @objc private func openWebDashboard() {
        daemon.enableWebDashboard { [weak self] url in
            guard let self = self else { return }
            guard let url = url else {
                self.showAlert(title: "Dashboard Unavailable", message: "Could not start or locate the Port Authority web dashboard.", style: .warning)
                return
            }
            NSWorkspace.shared.open(url)
        }
    }

    @objc private func installCLI() {
        guard let bin = daemon.locateBinary() else {
            showAlert(title: "Binary Not Found", message: "Could not locate bundled 'port-authority' binary.", style: .warning)
            return
        }
        CLIInstaller.installSymlink(binaryURL: bin)
    }

    @objc private func toggleClaudeIntegration() {
        guard let bin = daemon.locateBinary() else {
            showAlert(title: "Binary Not Found", message: "Could not locate bundled 'port-authority' binary.", style: .warning)
            return
        }
        if isClaudeConnected {
            promptDisconnectClaude(binaryURL: bin)
        } else {
            previewAndConnectClaude(binaryURL: bin)
        }
    }

    private func previewAndConnectClaude(binaryURL: URL) {
        runBinary(binaryURL, args: ["install", "claude", "--dry-run"]) { [weak self] result in
            guard let self = self else { return }
            guard result.status == 0 else {
                let msg = self.formatCommandFailure(result, fallback: "Could not preview Claude Code configuration changes.")
                self.showAlert(title: "Cannot Connect Claude Code", message: msg, style: .warning)
                return
            }

            let diffText = result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
            NSApp.activate(ignoringOtherApps: true)
            let alert = NSAlert()
            alert.messageText = "Connect Claude Code?"
            alert.informativeText = "Review the exact changes Port Authority will apply to your Claude Code MCP and hook configuration."
            alert.alertStyle = .informational
            alert.addButton(withTitle: "Install")
            alert.addButton(withTitle: "Cancel")
            if !diffText.isEmpty {
                alert.accessoryView = self.makeDiffScrollView(diffText)
            } else {
                alert.informativeText = "Claude Code is already configured with no file changes needed."
            }

            if alert.runModal() == .alertFirstButtonReturn {
                self.runBinary(binaryURL, args: ["install", "claude"]) { [weak self] installResult in
                    guard let self = self else { return }
                    self.daemon.refreshClaudeStatus()
                    self.daemon.fetchState(refresh: false) { _ in }
                    if installResult.status == 0 {
                        let summary = [installResult.stdout, installResult.stderr]
                            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                            .filter { !$0.isEmpty }
                            .joined(separator: "\n\n")
                        self.showAlert(
                            title: "Claude Code Connected",
                            message: summary.isEmpty ? "MCP server and hooks installed." : summary,
                            style: .informational
                        )
                    } else {
                        let msg = self.formatCommandFailure(installResult, fallback: "Installation failed.")
                        self.showAlert(title: "Install Failed", message: msg, style: .warning)
                    }
                }
            }
        }
    }

    private func promptDisconnectClaude(binaryURL: URL) {
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.messageText = "Disconnect Claude Code?"
        alert.informativeText = "Port Authority will restore only the MCP and hook entries it installed using its manifest."
        alert.alertStyle = .informational
        alert.addButton(withTitle: "Disconnect")
        alert.addButton(withTitle: "Cancel")

        if alert.runModal() == .alertFirstButtonReturn {
            runBinary(binaryURL, args: ["uninstall", "claude"]) { [weak self] result in
                guard let self = self else { return }
                self.daemon.refreshClaudeStatus()
                self.daemon.fetchState(refresh: false) { _ in }
                if result.status == 0 {
                    let summary = [result.stdout, result.stderr]
                        .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                        .filter { !$0.isEmpty }
                        .joined(separator: "\n\n")
                    self.showAlert(
                        title: "Claude Code Disconnected",
                        message: summary.isEmpty ? "Removed Port Authority MCP server and hooks." : summary,
                        style: .informational
                    )
                } else {
                    let msg = self.formatCommandFailure(result, fallback: "Uninstall failed.")
                    self.showAlert(title: "Disconnect Failed", message: msg, style: .warning)
                }
            }
        }
    }

    private func makeDiffScrollView(_ text: String) -> NSScrollView {
        let width: CGFloat = 540
        let height: CGFloat = 240
        let scroll = NSScrollView(frame: NSRect(x: 0, y: 0, width: width, height: height))
        scroll.hasVerticalScroller = true
        scroll.hasHorizontalScroller = true
        scroll.autohidesScrollers = true
        scroll.borderType = .bezelBorder

        let textView = NSTextView(frame: NSRect(x: 0, y: 0, width: width, height: height))
        textView.isEditable = false
        textView.isSelectable = true
        textView.isHorizontallyResizable = true
        textView.isVerticallyResizable = true
        textView.textContainer?.widthTracksTextView = false
        textView.textContainer?.containerSize = NSSize(width: CGFloat.greatestFiniteMagnitude, height: CGFloat.greatestFiniteMagnitude)
        textView.font = NSFont.monospacedSystemFont(ofSize: 11.5, weight: .regular)
        textView.string = text

        scroll.documentView = textView
        return scroll
    }

    private func runBinary(_ binaryURL: URL, args: [String], completion: @escaping @MainActor (CommandResult) -> Void) {
        DispatchQueue.global(qos: .userInitiated).async {
            let proc = Process()
            let stdoutPipe = Pipe()
            let stderrPipe = Pipe()
            proc.executableURL = binaryURL
            proc.arguments = args
            proc.standardOutput = stdoutPipe
            proc.standardError = stderrPipe

            var outData = Data()
            var errData = Data()
            let group = DispatchGroup()

            do {
                try proc.run()
            } catch {
                let failure = CommandResult(status: -1, stdout: "", stderr: error.localizedDescription)
                Task { @MainActor in completion(failure) }
                return
            }

            group.enter()
            DispatchQueue.global(qos: .userInitiated).async {
                outData = stdoutPipe.fileHandleForReading.readDataToEndOfFile()
                group.leave()
            }
            group.enter()
            DispatchQueue.global(qos: .userInitiated).async {
                errData = stderrPipe.fileHandleForReading.readDataToEndOfFile()
                group.leave()
            }

            group.wait()
            proc.waitUntilExit()

            let result = CommandResult(
                status: proc.terminationStatus,
                stdout: String(data: outData, encoding: .utf8) ?? "",
                stderr: String(data: errData, encoding: .utf8) ?? ""
            )
            Task { @MainActor in completion(result) }
        }
    }

    private func formatCommandFailure(_ result: CommandResult, fallback: String) -> String {
        let err = result.stderr.trimmingCharacters(in: .whitespacesAndNewlines)
        if !err.isEmpty { return err }
        let out = result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
        if !out.isEmpty { return out }
        return fallback
    }

    private func showAlert(title: String, message: String, style: NSAlert.Style) {
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.messageText = title
        alert.informativeText = message
        alert.alertStyle = style
        alert.addButton(withTitle: "OK")
        alert.runModal()
    }

    private func copyToPasteboard(_ text: String) {
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(text, forType: .string)
    }

    @objc private func copyMCPConfig() {
        let exePath = daemon.locateBinary()?.path ?? "port-authority"
        let snippet = """
        {
          "mcpServers": {
            "port-authority": {
              "command": "\(exePath)",
              "args": ["mcp"]
            }
          }
        }
        """
        copyToPasteboard(snippet)
    }

    @objc private func toggleLoginItem() {
        _ = LoginItemManager.toggle()
        if isMenuOpen {
            rebuildMenu(force: false)
        }
    }

    private var isSparkleConfigured: Bool {
        guard let feedURL = Bundle.main.object(forInfoDictionaryKey: "SUFeedURL") as? String,
              let edKey = Bundle.main.object(forInfoDictionaryKey: "SUPublicEDKey") as? String else {
            NSLog("PortAuthority: Sparkle update feed not configured — updater disabled")
            return false
        }
        let trimmedFeed = feedURL.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedFeed.isEmpty, trimmedFeed.hasPrefix("https://") else {
            NSLog("PortAuthority: Sparkle SUFeedURL invalid — updater disabled")
            return false
        }
        let trimmedKey = edKey.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmedKey.count == 44,
              trimmedKey.hasSuffix("="),
              !trimmedKey.uppercased().contains("REPLACE_WITH"),
              Data(base64Encoded: trimmedKey)?.count == 32 else {
            NSLog("PortAuthority: Sparkle SUPublicEDKey missing or placeholder — updater disabled")
            return false
        }
        return true
    }

    @objc private func checkForUpdates() {
        guard let updaterController = updaterController else { return }
        NSApp.activate(ignoringOtherApps: true)
        updaterController.checkForUpdates(nil)
    }

    @objc private func restartDaemon() {
        daemon.restart { [weak self] _ in
            guard let self = self, self.isMenuOpen else { return }
            self.rebuildMenu(force: false)
        }
    }

    @objc private func quitApp() {
        NSApp.terminate(nil)
    }
}
