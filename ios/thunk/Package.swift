// swift-tools-version:6.0
// liveswap-thunk turns an edited Swift source file into a liveswap patch: one @_dynamicReplacement per
// member whose body changed since the baseline build. See docs/liveswap.md, "iOS real-source builder".
import PackageDescription

let package = Package(
    name: "liveswap-thunk",
    platforms: [.macOS(.v14)],
    dependencies: [
        .package(url: "https://github.com/swiftlang/swift-syntax.git", exact: "604.0.0"),
    ],
    targets: [
        .target(
            name: "Thunk",
            dependencies: [
                .product(name: "SwiftSyntax", package: "swift-syntax"),
                .product(name: "SwiftParser", package: "swift-syntax"),
                .product(name: "SwiftParserDiagnostics", package: "swift-syntax"),
            ]
        ),
        .executableTarget(name: "liveswap-thunk", dependencies: ["Thunk"]),
        .testTarget(name: "ThunkTests", dependencies: ["Thunk"]),
    ]
)
