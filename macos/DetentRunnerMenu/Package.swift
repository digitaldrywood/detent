// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "DetentRunnerMenu",
    platforms: [
        .macOS(.v13),
    ],
    products: [
        .library(name: "DetentRunnerMenuCore", targets: ["DetentRunnerMenuCore"]),
        .executable(name: "DetentRunnerMenu", targets: ["DetentRunnerMenu"]),
    ],
    targets: [
        .target(
            name: "DetentRunnerMenuCore"
        ),
        .executableTarget(
            name: "DetentRunnerMenu",
            dependencies: ["DetentRunnerMenuCore"]
        ),
        .testTarget(
            name: "DetentRunnerMenuCoreTests",
            dependencies: ["DetentRunnerMenuCore"]
        ),
    ]
)
