// swift-tools-version: 5.10
import PackageDescription

let package = Package(
    name: "PortAuthorityApp",
    platforms: [
        .macOS(.v13)
    ],
    products: [
        .executable(name: "PortAuthorityApp", targets: ["PortAuthorityApp"])
    ],
    dependencies: [
        .package(url: "https://github.com/sparkle-project/Sparkle", from: "2.5.0")
    ],
    targets: [
        .executableTarget(
            name: "PortAuthorityApp",
            dependencies: [
                .product(name: "Sparkle", package: "Sparkle")
            ],
            path: "Sources/PortAuthorityApp",
            linkerSettings: [
                .linkedFramework("AppKit"),
                .linkedFramework("ServiceManagement"),
                .linkedFramework("Sparkle", .when(platforms: [.macOS]))
            ]
        )
    ]
)
