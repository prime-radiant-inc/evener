import AppWireTypes
import EvenerCore
import Testing
@testable import EvenerUI

@MainActor
struct LaunchFieldSeedTests {
    private let inherited: JSONValue = .array([.string("/repo/shipped.json")])
    private let chosen: JSONValue = .array([.string("/home/me/mine.json")])

    @Test func anInheritedPathListIsNotCopiedIntoTheLaunchsOwn() {
        let paths = LaunchOption(wireField: "mcpConfigs", kind: "pathList")
        #expect(LaunchFieldEditor.seed(paths, original: nil, inherited: inherited) == nil)
        #expect(LaunchFieldEditor.seed(paths, original: chosen, inherited: inherited) == chosen)
    }

    @Test func aListThatReplacesTheInheritedOneStartsFromIt() {
        let models = LaunchOption(wireField: "modelFallbacks", kind: "modelList")
        #expect(LaunchFieldEditor.seed(models, original: nil, inherited: inherited) == inherited)
    }

    @Test func aBooleanOverrideStartsFromTheInheritedValueUntilItIsOverriddenOff() {
        let spawning = LaunchOption(
            wireField: "sessionSpawning", kind: "boolean", defaultableLayers: ["global"], perLaunch: true,
            builtinDefaultBool: false
        )
        #expect(LaunchFieldEditor.seed(spawning, original: nil, inherited: .bool(false)) == .bool(false))
        #expect(LaunchFieldEditor.seed(spawning, original: .bool(false), inherited: .bool(true)) == .bool(false))
    }
}
