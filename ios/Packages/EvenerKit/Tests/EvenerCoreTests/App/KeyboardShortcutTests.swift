import AppWireTypes
import Testing
@testable import EvenerCore

@MainActor struct KeyboardShortcutTests {
    @Test func editingOneShortcutPreservesOtherPlatformsAndRejectsAStaleRevision() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        defer { withExtendedLifetime(harness) {} }
        let shortcuts = hub.keyboardShortcuts
        try await settled("the hub shortcut revision loads") { shortcuts.canEdit }
        let unknown = KeybindingsRule(action: "future.desktopOnly", chord: "Meta+P Meta+B")
        let desktop = KeybindingsRule(action: ShortcutAction.nextPane.rawValue, chord: "Alt+P")
        let external = try await hub.session.call(.evenerSettingsKeybindingsPatch,
            KeybindingsPatchParams(expectedRevision: 0, config: KeybindingsConfig(version: 1, rules: [unknown, desktop])))
        try await settled("a different client's notification reaches the shortcut editor") {
            shortcuts.overrides?.revision == external.revision
        }
        await #expect(throws: ShortcutError.self) { try await shortcuts.save(.set("Meta+L"), for: .find, revision: 0) }
        await #expect(throws: ShortcutError.self) { try await shortcuts.save(.set("Alt+P"), for: .find, revision: external.revision) }
        await #expect(throws: ShortcutError.self) { try await shortcuts.save(.set("Meta+KeyW"), for: .find, revision: external.revision) }
        await #expect(throws: ShortcutError.self) { try await shortcuts.save(.set("Meta+(Key[GW])"), for: .find, revision: external.revision) }
        await #expect(throws: ShortcutError.self) { try await shortcuts.save(.set("Control+I G"), for: .find, revision: external.revision) }
        try await shortcuts.save(.set("Meta+G"), for: .find, revision: external.revision)
        let rebound = try await hub.session.call(.evenerSettingsKeybindingsGet, NoParams())
        #expect(rebound.rules == [unknown, desktop, KeybindingsRule(action: ShortcutAction.find.rawValue, chord: "Meta+G")])
        #expect(shortcuts.sequences(for: .find).first?.first?.matches("g", modifiers: .command) == true)
        try await shortcuts.save(.unbind, for: .find, revision: rebound.revision)
        #expect(shortcuts.sequences(for: .find).isEmpty)
        try await shortcuts.save(.reset, for: .find, revision: try #require(shortcuts.overrides?.revision))
        let restored = try await hub.session.call(.evenerSettingsKeybindingsGet, NoParams())
        #expect(restored.rules == [unknown, desktop])
        #expect(shortcuts.sequences(for: .find).contains { $0.first?.matches("f", modifiers: .command) == true })
    }

    @Test func aSharedPatternRunsForMatchingKeyCodesAndOptionalModifiers() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        defer { withExtendedLifetime(harness) {} }
        let shortcuts = hub.keyboardShortcuts
        try await settled("the shortcut document is ready") { shortcuts.canEdit }
        let config = KeybindingsConfig(version: 1, rules: [
            KeybindingsRule(action: ShortcutAction.find.rawValue, chord: "Meta+[Shift]+(KeyG|KeyH) (ArrowUp|ArrowDown)"),
            KeybindingsRule(action: ShortcutAction.top.rawValue, chord: "Meta+G")
        ])
        let applied = try await hub.session.call(.evenerSettingsKeybindingsPatch, KeybindingsPatchParams(expectedRevision: 0, config: config))
        try await settled("incoming patterns are visible") { shortcuts.overrides?.revision == applied.revision }
        let sequence = try #require(shortcuts.sequences(for: .find).first)
        #expect(sequence.count == 2)
        #expect(sequence.first?.matches("g", modifiers: .command) == true)
        #expect(sequence.first?.matches("h", modifiers: [.command, .shift]) == true)
        #expect(sequence.first?.matches("g", modifiers: .control) == false)
        #expect(sequence.first?.matches("k", modifiers: .command) == false)
        #expect(sequence.last?.matches("ArrowDown", modifiers: []) == true)
        #expect(shortcuts.issue(for: .top) != nil)
        #expect(shortcuts.sequences(for: .top).first?.first?.matches("Home", modifiers: .option) == true)
    }
}
