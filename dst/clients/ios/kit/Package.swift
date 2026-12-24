// swift-tools-version: 6.2
import PackageDescription

// The iPhone app's own logic (ios/Packages/EvenerKit), built for Linux.
//
// build.sh assembles this package: Sources/<target> are copies of the
// production sources, each with the files of overlay/<target> added, and the
// modules Linux lacks come from shims/. No production file is edited.
let foundation: [SwiftSetting] = [
    // Corelibs Foundation keeps URLSession in a module of its own.
    .unsafeFlags(["-Xfrontend", "-import-module", "-Xfrontend", "FoundationNetworking"]),
]

let package = Package(
    name: "EvenerIOSClientHost",
    dependencies: [
        .package(url: "https://github.com/swiftlang/swift-markdown.git", exact: "0.9.0"),
    ],
    targets: [
        .target(name: "CryptoKit", dependencies: ["CTweetNaCl"], path: "shims/CryptoKit"),
        .target(name: "os", path: "shims/os"),
        .target(name: "CoreGraphics", path: "shims/CoreGraphics"),
        .target(name: "CoreText", path: "shims/CoreText"),
        .target(name: "ImageIO", path: "shims/ImageIO"),
        .target(name: "UniformTypeIdentifiers", path: "shims/UniformTypeIdentifiers"),
        .systemLibrary(name: "Darwin", path: "shims/Darwin"),
        .systemLibrary(name: "zlib", path: "shims/zlib"),

        // The deterministic executor every module's concurrency runs on.
        .target(name: "SimScheduler"),

        .target(name: "AppWireTypes"),
        .target(name: "AppWire", dependencies: ["AppWireTypes"], swiftSettings: foundation),
        .target(
            name: "CTweetNaCl", exclude: ["README.md", "tweetnacl.c"],
            cSettings: [.define("memset_s(at,size,byte,count)", to: "memset(at,byte,count)")]),
        .target(
            name: "HubPairing", dependencies: ["AppWireTypes", "CTweetNaCl", "CryptoKit", "zlib"],
            exclude: ["KeychainHubCredentialStore.swift"], swiftSettings: foundation),
        .target(name: "EvenerMarkdown", dependencies: [.product(name: "Markdown", package: "swift-markdown")]),
        .target(
            name: "EvenerCore",
            dependencies: [
                "AppWire", "AppWireTypes", "EvenerMarkdown", "HubPairing",
                "CryptoKit", "os", "CoreGraphics", "CoreText", "ImageIO", "UniformTypeIdentifiers", "Darwin",
                "SimScheduler",
            ],
            exclude: ["Demo/DemoImages.swift"], swiftSettings: foundation),

        // The host itself. Its symbols are exported so that its
        // swift_stdlib_random is the one the runtime libraries find.
        .executableTarget(
            name: "EvenerIOSHost",
            dependencies: ["EvenerCore", "AppWire", "AppWireTypes", "HubPairing", "CryptoKit", "SimScheduler"],
            swiftSettings: foundation, linkerSettings: [.unsafeFlags(["-Xlinker", "--export-dynamic"])]),
    ],
    swiftLanguageModes: [.v6]
)
