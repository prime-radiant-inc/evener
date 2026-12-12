// swift-tools-version: 6.2
import PackageDescription

// The Evener iOS app's views. iOS only: build it through the app scheme with
// scripts/build-app.sh, not with `swift build`.
let package = Package(
    name: "EvenerUI",
    platforms: [
        .iOS("27.1"),
    ],
    products: [
        .library(name: "EvenerDesign", targets: ["EvenerDesign"]),
        .library(name: "EvenerUI", targets: ["EvenerUI"]),
    ],
    dependencies: [
        .package(path: "../EvenerKit"),
        .package(url: "https://github.com/appstefan/highlightswift.git", exact: "1.2.0"),
    ],
    targets: [
        // Theme, type, status marks, and Markdown rendering. Knows nothing
        // about hubs or sessions.
        .target(
            name: "EvenerDesign",
            dependencies: [.product(name: "EvenerMarkdown", package: "EvenerKit")],
            // Mermaid's browser build and the page script that draws with it.
            // ios/scripts/vendor-mermaid.sh updates the build.
            resources: [.copy("Mermaid")]
        ),

        // Board, Conversation, sheets, pairing.
        .target(
            name: "EvenerUI",
            dependencies: [
                "EvenerDesign",
                .product(name: "EvenerCore", package: "EvenerKit"),
                .product(name: "AppWire", package: "EvenerKit"),
                .product(name: "AppWireTypes", package: "EvenerKit"),
                .product(name: "HubPairing", package: "EvenerKit"),
                .product(name: "HighlightSwift", package: "highlightswift"),
            ]
        ),
        .testTarget(name: "EvenerViewTests", dependencies: ["EvenerUI"], resources: [.copy("Fixtures/swatch.heic")]),
    ],
    swiftLanguageModes: [.v6]
)
