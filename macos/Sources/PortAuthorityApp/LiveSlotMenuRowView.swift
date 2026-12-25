import AppKit

private final class RowIconButton: NSButton {
    private let hoverTint: NSColor
    private var trackingAreaRef: NSTrackingArea?
    private var isPointerInside = false {
        didSet {
            if oldValue != isPointerInside {
                needsDisplay = true
            }
        }
    }

    init(
        symbolName: String,
        accessibilityTitle: String,
        toolTip: String,
        tintColor: NSColor,
        hoverTint: NSColor,
        target: AnyObject?,
        action: Selector?
    ) {
        self.hoverTint = hoverTint
        super.init(frame: NSRect(x: 0, y: 0, width: 20, height: 20))
        translatesAutoresizingMaskIntoConstraints = false
        isBordered = false
        bezelStyle = .regularSquare
        imagePosition = .imageOnly
        imageScaling = .scaleProportionallyDown
        setButtonType(.momentaryChange)
        if let symbol = NSImage(systemSymbolName: symbolName, accessibilityDescription: accessibilityTitle) {
            let config = NSImage.SymbolConfiguration(pointSize: 11, weight: .medium)
            let configured = symbol.withSymbolConfiguration(config) ?? symbol
            configured.isTemplate = true
            image = configured
        }
        contentTintColor = tintColor
        self.toolTip = toolTip
        self.target = target
        self.action = action
        setAccessibilityLabel(accessibilityTitle)

        NSLayoutConstraint.activate([
            widthAnchor.constraint(equalToConstant: 20),
            heightAnchor.constraint(equalToConstant: 20),
        ])
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    override func acceptsFirstMouse(for event: NSEvent?) -> Bool {
        true
    }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let existing = trackingAreaRef {
            removeTrackingArea(existing)
        }
        let area = NSTrackingArea(
            rect: .zero,
            options: [.mouseEnteredAndExited, .activeAlways, .inVisibleRect],
            owner: self,
            userInfo: nil
        )
        addTrackingArea(area)
        trackingAreaRef = area
    }

    override func mouseEntered(with event: NSEvent) {
        isPointerInside = isEnabled
    }

    override func mouseExited(with event: NSEvent) {
        isPointerInside = false
    }

    override func viewDidMoveToWindow() {
        super.viewDidMoveToWindow()
        if window == nil {
            isPointerInside = false
        }
    }

    override func draw(_ dirtyRect: NSRect) {
        if isEnabled && (isPointerInside || isHighlighted) {
            let path = NSBezierPath(roundedRect: bounds.insetBy(dx: 1, dy: 1), xRadius: 4, yRadius: 4)
            hoverTint.setFill()
            path.fill()
        }
        super.draw(dirtyRect)
    }
}

final class LiveSlotMenuRowView: NSView {
    static let defaultWidth: CGFloat = 356
    static let defaultHeight: CGFloat = 26

    private let onOpen: () -> Void
    private let onCopy: () -> Void
    private let onReveal: () -> Void
    private let onStop: () -> Void
    private let hasDrift: Bool

    private let dotView = NSView()
    private let titleLabel = NSTextField(labelWithString: "")
    private let actionButtonsContainer = NSStackView()
    private let trailingStack = NSStackView()
    private let portLabel = NSTextField(labelWithString: "")

    private var actionButtons: [RowIconButton] = []
    private var trackingAreaRef: NSTrackingArea?
    private var isHovered = false {
        didSet {
            if oldValue != isHovered {
                actionButtonsContainer.isHidden = !isHovered
                needsDisplay = true
            }
        }
    }

    override var intrinsicContentSize: NSSize {
        NSSize(width: Self.defaultWidth, height: Self.defaultHeight)
    }

    init(
        projectName: String,
        slotName: String,
        branch: String?,
        port: Int,
        projectPath: String,
        driftNote: String?,
        onOpen: @escaping () -> Void,
        onCopy: @escaping () -> Void,
        onReveal: @escaping () -> Void,
        onStop: @escaping () -> Void
    ) {
        self.onOpen = onOpen
        self.onCopy = onCopy
        self.onReveal = onReveal
        self.onStop = onStop
        let trimmedDrift = driftNote?.trimmingCharacters(in: .whitespacesAndNewlines)
        let resolvedDrift = (trimmedDrift?.isEmpty == false) ? trimmedDrift : nil
        self.hasDrift = resolvedDrift != nil

        super.init(frame: NSRect(x: 0, y: 0, width: Self.defaultWidth, height: Self.defaultHeight))
        autoresizingMask = [.width]

        let urlString = "http://localhost:\(port)"
        let driftSuffix = resolvedDrift.map { " — \($0)" } ?? ""
        toolTip = "\(urlString)\(driftSuffix) (Click to open, ⌥-click to copy)"

        configureDot()
        configureTitleLabel(projectName: projectName, slotName: slotName, branch: branch)
        configureActionButtons(port: port, slotName: slotName, projectPath: projectPath, urlString: urlString)
        configurePortLabel(port: port)
        configureLayout()
        configureAccessibility(
            projectName: projectName,
            slotName: slotName,
            branch: branch,
            port: port,
            driftNote: resolvedDrift
        )
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    private func configureDot() {
        dotView.translatesAutoresizingMaskIntoConstraints = false
        dotView.wantsLayer = true
        dotView.layer?.cornerRadius = 3
        updateDotColor()
    }

    private func updateDotColor() {
        let color: NSColor = hasDrift ? .paWarningIcon : .systemGreen
        effectiveAppearance.performAsCurrentDrawingAppearance {
            dotView.layer?.backgroundColor = color.cgColor
        }
    }

    override func viewDidChangeEffectiveAppearance() {
        super.viewDidChangeEffectiveAppearance()
        updateDotColor()
    }

    private func configureTitleLabel(projectName: String, slotName: String, branch: String?) {
        let font = NSFont.menuFont(ofSize: 13)
        let attributed = NSMutableAttributedString(
            string: projectName,
            attributes: [
                .font: font,
                .foregroundColor: NSColor.labelColor,
            ]
        )

        let hasSubSlot = !slotName.isEmpty && slotName != "web"
        if hasSubSlot {
            attributed.append(NSAttributedString(
                string: " / \(slotName)",
                attributes: [
                    .font: font,
                    .foregroundColor: NSColor.secondaryLabelColor,
                ]
            ))
        }

        if let branch = branch, !branch.isEmpty {
            attributed.append(NSAttributedString(
                string: " [\(branch)]",
                attributes: [
                    .font: font,
                    .foregroundColor: hasSubSlot ? NSColor.tertiaryLabelColor : NSColor.secondaryLabelColor,
                ]
            ))
        }

        titleLabel.translatesAutoresizingMaskIntoConstraints = false
        titleLabel.attributedStringValue = attributed
        titleLabel.lineBreakMode = .byTruncatingTail
        titleLabel.maximumNumberOfLines = 1
        titleLabel.usesSingleLineMode = true
        titleLabel.cell?.truncatesLastVisibleLine = true
        titleLabel.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        titleLabel.setContentHuggingPriority(.defaultLow, for: .horizontal)
    }

    private func configureActionButtons(port: Int, slotName: String, projectPath: String, urlString: String) {
        let copyButton = RowIconButton(
            symbolName: "doc.on.doc",
            accessibilityTitle: "Copy \(urlString)",
            toolTip: "Copy \(urlString)",
            tintColor: .secondaryLabelColor,
            hoverTint: NSColor.labelColor.withAlphaComponent(0.12),
            target: self,
            action: #selector(handleCopyButton)
        )

        let revealButton = RowIconButton(
            symbolName: "folder",
            accessibilityTitle: "Reveal Project Folder in Finder",
            toolTip: "Reveal Project Folder in Finder",
            tintColor: .secondaryLabelColor,
            hoverTint: NSColor.labelColor.withAlphaComponent(0.12),
            target: self,
            action: #selector(handleRevealButton)
        )
        revealButton.isEnabled = !projectPath.isEmpty

        let stopButton = RowIconButton(
            symbolName: "stop.fill",
            accessibilityTitle: "Stop \(slotName) (:\(port))",
            toolTip: "Stop \(slotName) (:\(port))",
            tintColor: .systemRed,
            hoverTint: NSColor.systemRed.withAlphaComponent(0.16),
            target: self,
            action: #selector(handleStopButton)
        )

        actionButtons = [copyButton, revealButton, stopButton]

        actionButtonsContainer.translatesAutoresizingMaskIntoConstraints = false
        actionButtonsContainer.orientation = .horizontal
        actionButtonsContainer.alignment = .centerY
        actionButtonsContainer.spacing = 2
        actionButtonsContainer.detachesHiddenViews = true
        actionButtonsContainer.setContentCompressionResistancePriority(.required, for: .horizontal)
        actionButtonsContainer.setContentHuggingPriority(.required, for: .horizontal)
        for button in actionButtons {
            actionButtonsContainer.addArrangedSubview(button)
        }
        actionButtonsContainer.isHidden = true
    }

    private func configurePortLabel(port: Int) {
        portLabel.translatesAutoresizingMaskIntoConstraints = false
        portLabel.stringValue = ":\(port)"
        portLabel.font = NSFont.monospacedSystemFont(ofSize: 12, weight: hasDrift ? .semibold : .medium)
        portLabel.textColor = hasDrift ? .paWarningText : .secondaryLabelColor
        portLabel.alignment = .right
        portLabel.lineBreakMode = .byClipping
        portLabel.maximumNumberOfLines = 1
        portLabel.usesSingleLineMode = true
        portLabel.setContentCompressionResistancePriority(.required, for: .horizontal)
        portLabel.setContentHuggingPriority(.required, for: .horizontal)
    }

    private func configureLayout() {
        trailingStack.translatesAutoresizingMaskIntoConstraints = false
        trailingStack.orientation = .horizontal
        trailingStack.alignment = .centerY
        trailingStack.spacing = 4
        trailingStack.detachesHiddenViews = true
        trailingStack.setContentCompressionResistancePriority(.required, for: .horizontal)
        trailingStack.setContentHuggingPriority(.required, for: .horizontal)
        trailingStack.addArrangedSubview(actionButtonsContainer)
        trailingStack.addArrangedSubview(portLabel)

        addSubview(dotView)
        addSubview(titleLabel)
        addSubview(trailingStack)

        NSLayoutConstraint.activate([
            dotView.leadingAnchor.constraint(equalTo: leadingAnchor, constant: 14),
            dotView.centerYAnchor.constraint(equalTo: centerYAnchor),
            dotView.widthAnchor.constraint(equalToConstant: 6),
            dotView.heightAnchor.constraint(equalToConstant: 6),

            titleLabel.leadingAnchor.constraint(equalTo: dotView.trailingAnchor, constant: 8),
            titleLabel.centerYAnchor.constraint(equalTo: centerYAnchor),

            trailingStack.leadingAnchor.constraint(greaterThanOrEqualTo: titleLabel.trailingAnchor, constant: 12),
            trailingStack.trailingAnchor.constraint(equalTo: trailingAnchor, constant: -14),
            trailingStack.centerYAnchor.constraint(equalTo: centerYAnchor),
        ])
    }

    private func configureAccessibility(
        projectName: String,
        slotName: String,
        branch: String?,
        port: Int,
        driftNote: String?
    ) {
        var parts: [String] = [projectName]
        if !slotName.isEmpty && slotName != "web" {
            parts.append(slotName)
        }
        if let branch = branch, !branch.isEmpty {
            parts.append("branch \(branch)")
        }
        parts.append("port \(port)")
        if let driftNote = driftNote {
            parts.append(driftNote)
        }
        setAccessibilityRole(.menuItem)
        setAccessibilityLabel(parts.joined(separator: ", "))
    }

    override func accessibilityPerformPress() -> Bool {
        enclosingMenuItem?.menu?.cancelTracking()
        onOpen()
        return true
    }

    // MARK: - Tracking & Drawing

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let existing = trackingAreaRef {
            removeTrackingArea(existing)
        }
        let area = NSTrackingArea(
            rect: .zero,
            options: [.mouseEnteredAndExited, .mouseMoved, .activeAlways, .inVisibleRect],
            owner: self,
            userInfo: nil
        )
        addTrackingArea(area)
        trackingAreaRef = area
    }

    override func mouseEntered(with event: NSEvent) {
        isHovered = true
    }

    override func mouseMoved(with event: NSEvent) {
        let local = convert(event.locationInWindow, from: nil)
        isHovered = bounds.contains(local)
    }

    override func mouseExited(with event: NSEvent) {
        isHovered = false
    }

    override func viewDidMoveToWindow() {
        super.viewDidMoveToWindow()
        if window == nil {
            isHovered = false
        }
    }

    override func draw(_ dirtyRect: NSRect) {
        if isHovered || (enclosingMenuItem?.isHighlighted == true) {
            let pill = NSBezierPath(roundedRect: bounds.insetBy(dx: 6, dy: 1), xRadius: 5, yRadius: 5)
            NSColor.labelColor.withAlphaComponent(0.10).setFill()
            pill.fill()
        }
        super.draw(dirtyRect)
    }

    // MARK: - Mouse Events

    override func acceptsFirstMouse(for event: NSEvent?) -> Bool {
        true
    }

    override func hitTest(_ point: NSPoint) -> NSView? {
        let localPoint = superview != nil ? convert(point, from: superview) : point
        guard bounds.contains(localPoint) else { return nil }
        if !actionButtonsContainer.isHidden {
            for button in actionButtons where button.isEnabled {
                let buttonPoint = button.convert(localPoint, from: self)
                if button.bounds.contains(buttonPoint) {
                    return button
                }
            }
        }
        return self
    }

    override func mouseDown(with event: NSEvent) {
        // Consume mouseDown so NSMenu's tracking run loop delivers mouseUp to this view.
    }

    override func mouseUp(with event: NSEvent) {
        let local = convert(event.locationInWindow, from: nil)
        guard bounds.contains(local) else { return }
        enclosingMenuItem?.menu?.cancelTracking()
        if event.modifierFlags.contains(.option) {
            onCopy()
        } else {
            onOpen()
        }
    }

    // MARK: - Hover Button Actions

    @objc private func handleCopyButton() {
        enclosingMenuItem?.menu?.cancelTracking()
        onCopy()
    }

    @objc private func handleRevealButton() {
        enclosingMenuItem?.menu?.cancelTracking()
        onReveal()
    }

    @objc private func handleStopButton() {
        enclosingMenuItem?.menu?.cancelTracking()
        onStop()
    }
}
