import AppKit

extension NSColor {
    /// Appearance-aware high-contrast amber for warning/drift text over translucent menus.
    static let paWarningText = NSColor(name: "PAWarningText") { appearance in
        switch appearance.bestMatch(from: [
            .accessibilityHighContrastDarkAqua,
            .accessibilityHighContrastVibrantDark,
            .darkAqua,
            .vibrantDark,
            .accessibilityHighContrastAqua,
            .accessibilityHighContrastVibrantLight,
            .aqua,
            .vibrantLight,
        ]) {
        case .accessibilityHighContrastDarkAqua, .accessibilityHighContrastVibrantDark:
            return NSColor(srgbRed: 1.0, green: 0.76, blue: 0.35, alpha: 1.0)
        case .darkAqua, .vibrantDark:
            return NSColor(srgbRed: 1.0, green: 0.68, blue: 0.22, alpha: 1.0)
        case .accessibilityHighContrastAqua, .accessibilityHighContrastVibrantLight:
            return NSColor(srgbRed: 0.56, green: 0.20, blue: 0.0, alpha: 1.0)
        default:
            return NSColor(srgbRed: 0.68, green: 0.27, blue: 0.0, alpha: 1.0)
        }
    }

    /// Appearance-aware amber for status dots, conflict icons, and menu-bar warning badges.
    static let paWarningIcon = NSColor(name: "PAWarningIcon") { appearance in
        switch appearance.bestMatch(from: [
            .accessibilityHighContrastDarkAqua,
            .accessibilityHighContrastVibrantDark,
            .darkAqua,
            .vibrantDark,
            .accessibilityHighContrastAqua,
            .accessibilityHighContrastVibrantLight,
            .aqua,
            .vibrantLight,
        ]) {
        case .accessibilityHighContrastDarkAqua, .accessibilityHighContrastVibrantDark:
            return NSColor(srgbRed: 1.0, green: 0.72, blue: 0.25, alpha: 1.0)
        case .darkAqua, .vibrantDark:
            return NSColor(srgbRed: 1.0, green: 0.62, blue: 0.04, alpha: 1.0)
        case .accessibilityHighContrastAqua, .accessibilityHighContrastVibrantLight:
            return NSColor(srgbRed: 0.65, green: 0.25, blue: 0.0, alpha: 1.0)
        default:
            return NSColor(srgbRed: 0.78, green: 0.33, blue: 0.0, alpha: 1.0)
        }
    }
}
