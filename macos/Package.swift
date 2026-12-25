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
    targets: [
        .executableTarget(
            name: "PortAuthorityApp",
            path: "Sources/PortAuthorityApp",
            linkerSettings: [
                .linkedFramework("AppKit"),
                .linkedFramework("ServiceManagement")
            ]
        )
    ]
)
