import AppKit
import Foundation

enum CLIInstaller {
    static func installSymlink(binaryURL: URL) {
        let fm = FileManager.default
        let primaryDir = URL(fileURLWithPath: "/usr/local/bin")
        let fallbackDir = URL(fileURLWithPath: "\(NSHomeDirectory())/.local/bin")

        let targetDir: URL
        var needsPathNote = false
        if fm.isWritableFile(atPath: primaryDir.path) {
            targetDir = primaryDir
        } else {
            targetDir = fallbackDir
            try? fm.createDirectory(at: fallbackDir, withIntermediateDirectories: true)
            let pathEnv = ProcessInfo.processInfo.environment["PATH"] ?? ""
            needsPathNote = !pathEnv.split(separator: ":").contains(Substring(fallbackDir.path))
        }

        let primaryLink = targetDir.appendingPathComponent("port-authority")
        let shorthandLink = targetDir.appendingPathComponent("pa")

        do {
            if entryExists(at: primaryLink.path, fileManager: fm) {
                try fm.removeItem(at: primaryLink)
            }
            try fm.createSymbolicLink(at: primaryLink, withDestinationURL: binaryURL)

            let shorthandStatus: String
            if !entryExists(at: shorthandLink.path, fileManager: fm) {
                try fm.createSymbolicLink(atPath: shorthandLink.path, withDestinationPath: "port-authority")
                shorthandStatus = "Also linked optional shorthand:\n\(shorthandLink.path) -> port-authority"
            } else if isManagedPASymlink(at: shorthandLink.path, fileManager: fm) {
                try fm.removeItem(at: shorthandLink)
                try fm.createSymbolicLink(atPath: shorthandLink.path, withDestinationPath: "port-authority")
                shorthandStatus = "Updated optional shorthand:\n\(shorthandLink.path) -> port-authority"
            } else {
                shorthandStatus = "Left existing 'pa' untouched at \(shorthandLink.path) because it does not belong to Port Authority.app."
            }

            var message = "Linked 'port-authority' CLI to:\n\(primaryLink.path)\n\n\(shorthandStatus)\n\nRun `port-authority status` or `port-authority install claude` in your terminal."
            if needsPathNote {
                message += "\n\nAdd ~/.local/bin to your PATH:\nexport PATH=\"$HOME/.local/bin:$PATH\""
            }
            showAlert(title: "CLI Installed", message: message, style: .informational)
        } catch {
            showAlert(
                title: "Install Failed",
                message: "Could not symlink 'port-authority' to \(primaryLink.path): \(error.localizedDescription)",
                style: .warning
            )
        }
    }

    private static func entryExists(at path: String, fileManager fm: FileManager) -> Bool {
        if fm.fileExists(atPath: path) {
            return true
        }
        return (try? fm.destinationOfSymbolicLink(atPath: path)) != nil
    }

    private static func isManagedPASymlink(at path: String, fileManager fm: FileManager) -> Bool {
        guard let dest = try? fm.destinationOfSymbolicLink(atPath: path) else {
            return false
        }
        if dest.contains("Port Authority.app") {
            return true
        }
        // Handle a prior relative symlink `pa -> port-authority` only if that sibling resolves into Port Authority.app.
        if dest == "port-authority" || dest == "./port-authority" {
            let siblingPath = URL(fileURLWithPath: path).deletingLastPathComponent().appendingPathComponent("port-authority").path
            if let siblingDest = try? fm.destinationOfSymbolicLink(atPath: siblingPath),
               siblingDest.contains("Port Authority.app") {
                return true
            }
        }
        return false
    }

    private static func showAlert(title: String, message: String, style: NSAlert.Style) {
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.messageText = title
        alert.informativeText = message
        alert.alertStyle = style
        alert.addButton(withTitle: "OK")
        alert.runModal()
    }
}
