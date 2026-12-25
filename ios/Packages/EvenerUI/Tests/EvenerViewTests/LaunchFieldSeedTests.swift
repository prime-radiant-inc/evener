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
}
