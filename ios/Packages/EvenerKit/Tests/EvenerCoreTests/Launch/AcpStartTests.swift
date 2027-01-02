import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Starts on an installed (ACP) harness: the start carries only the host,
/// harness, project and prompt — the hub refuses a foreign harness start
/// that carries any native launch option (prepareLocalSpawn's refusal list)
/// — and a confinement the draft remembers from a native session cannot
/// silently ride or be dropped, so Start holds until it is cleared
/// (mobile-native/src/newSession/startGate.ts's access block, and
/// Spawn.tsx's held Access row).
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct AcpStartTests {
    private let photo = ComposerAttachment(
        marker: 1, kind: .image, mediaType: "image/png", data: Data(repeating: 3, count: 32), name: "shot.png")

    /// The form with an installed harness chosen: `fileInput` is true so the
    /// tests prove the rules key on the harness identity, not a capability.
    private func acpStore(
        _ hub: LaunchHub, persistence: (any Persistence)? = nil, selecting: Bool = true
    ) async throws -> LaunchStore {
        let store = makeStore(hub, persistence: persistence ?? InMemoryPersistence())
        let load = Task { try await store.loadHarnesses() }
        try await hub.answer("evener/harnesses/list", #"{"data":[{"id":"codex","kind":"acp","fileInput":true}]}"#)
        try await load.value
        if selecting { await store.selectHarness("codex") }
        return store
    }

    @Test func anInstalledHarnessStartCarriesOnlyThePlaceAndThePrompt() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = try await acpStore(hub)
        await store.setCwd("/project", refresh: false)
        // A remembered native choice must not ride the start: the hub
        // refuses any of these on a foreign harness.
        store.setManagerChoice(.thisProject)
        store.setAccessMode(.off)
        store.setPrompt("hello")
        #expect(!store.usesEvenerHarness)
        #expect(store.startBlockReason == nil)

        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        let params = try startParams(start)
        #expect(params.harness == "codex")
        #expect(params.input == [InputItem(type: "text", text: "hello")])
        #expect(params.modelProvider.isEmpty && params.model.isEmpty && params.reasoningEffort.isEmpty)
        #expect(params.launchOverrides == nil)
        #expect(!params.manager)
        #expect(!params.projectManager)
        // The wire itself carries none of the native options.
        #expect(start.handlerParams["model"] == nil)
        #expect(start.handlerParams["modelProvider"] == nil)
        #expect(start.handlerParams["reasoningEffort"] == nil)
        #expect(start.handlerParams["launchOverrides"] == nil)
        #expect(start.handlerParams["manager"] == nil)
        #expect(start.handlerParams["projectManager"] == nil)
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }

    @Test func aRememberedConfinementHoldsStartUntilTheAccessChoiceIsCleared() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = try await acpStore(hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("hello")
        store.setAccessMode(.readOnly)
        #expect(store.heldHarnessConfinement == .readOnly)
        let block = store.startBlockReason
        #expect(block == .harnessConfinement(.readOnly))
        #expect(block?.field == .access)
        #expect(await store.start() == .blocked)
        try await hub.settle()
        #expect(hub.sentCount("thread/start") == 0)

        // Clearing the Access choice releases the hold; the start that
        // goes out is a clean one.
        store.setAccessMode(nil)
        #expect(store.heldHarnessConfinement == nil)
        #expect(store.startBlockReason == nil)
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).launchOverrides == nil)
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }

    @Test func fullAccessIsNotAConfinementAnInstalledHarnessCannotHonor() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = try await acpStore(hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("hello")
        store.setAccessMode(.off)
        #expect(store.heldHarnessConfinement == nil)
        #expect(store.startBlockReason == nil)
        await hub.shutDown()
    }

    @Test func anInstalledHarnessTakesOnlyTextWithTheFirstPrompt() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = try await acpStore(hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("hello")
        // A staged photo stays visible and removable; it only holds Start.
        store.setStagedAttachments([photo])
        #expect(store.stagedAttachments == [photo])
        #expect(store.attachmentsUnsupported)
        #expect(await store.start() == .blocked)
        try await hub.settle()
        #expect(hub.sentCount("thread/start") == 0)

        store.setStagedAttachments([])
        #expect(!store.attachmentsUnsupported)
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).input == [InputItem(type: "text", text: "hello")])
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }

    @Test func anInstalledHarnessHoldsStartForARetainedSelectionUntilItIsRemoved() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = try await acpStore(hub, selecting: false)
        await store.setCwd("/project", refresh: false)
        // Insert a completion inline on the native harness, then switch to an
        // installed harness: the inline selection stays and holds Start.
        store.setPrompt("hello /pro")
        let completion = try #require(store.prompt.range(of: "/pro"))
        store.insertSelection(.skill("probe"), replacing: completion, with: "/probe ")
        #expect(store.selections.isEmpty)
        #expect(store.promptMentions.map(\.name) == ["probe"])
        await store.selectHarness("codex")
        #expect(store.knownForeignHarness)
        #expect(store.selectionsUnsupported)
        #expect(store.startBlockReason == .waiting)
        #expect(await store.start() == .blocked)
        try await hub.settle()
        #expect(hub.sentCount("thread/start") == 0)

        store.setPrompt("hello")
        #expect(store.promptMentions.isEmpty)
        #expect(!store.selectionsUnsupported)
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).input == [InputItem(type: "text", text: "hello")])
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }

    @Test func aDraftRememberingNativeChoicesStillStartsCleanOnAnInstalledHarness() async throws {
        // A draft saved by a build that let a foreign harness carry model,
        // manager and access choices: reopening it must not send them.
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        let persistence = InMemoryPersistence()
        try persistence.save(SavedLaunchDraft(
            draft: LaunchDraft(
                source: LaunchHost.local, cwd: "/project", prompt: "hello", attachments: [],
                model: LaunchModelChoice(provider: "p", model: "a"), reasoning: "high",
                accessMode: .readOnly, harness: "codex", manager: true, projectManager: true),
            unconfirmed: false,
            clientMutationId: nil
        ), forKey: LaunchStore.draftKey(hubID: hub.session.hub.id))
        await hub.connect()
        let store = makeStore(hub, persistence: persistence)
        // The sheet loads the harness list when it opens; the restored
        // draft's hold keys on the descriptor that names this harness
        // installed, so the test loads it the way the sheet does.
        let load = Task { try await store.loadHarnesses() }
        try await hub.answer("evener/harnesses/list", #"{"data":[{"id":"codex","kind":"acp","fileInput":true}]}"#)
        try await load.value
        #expect(store.harness == "codex")
        #expect(store.manager)
        #expect(store.projectManager)
        #expect(store.managerChoice == .thisProject)
        #expect(!store.startsAsManager && !store.startsAsProjectManager)
        #expect(!store.usesEvenerHarness)
        #expect(store.knownForeignHarness)
        // Switching back to a native harness restores the remembered role,
        // and returning to the installed harness withholds it again.
        await store.selectHarness("")
        #expect(store.managerChoice == .thisProject)
        #expect(store.startsAsManager && store.startsAsProjectManager)
        await store.selectHarness("codex")
        #expect(store.knownForeignHarness)
        #expect(store.manager && store.projectManager)
        #expect(store.managerChoice == .thisProject)
        #expect(!store.startsAsManager && !store.startsAsProjectManager)
        // The remembered confinement holds Start explained, as a fresh
        // choice does.
        #expect(store.heldHarnessConfinement == .readOnly)
        #expect(store.startBlockReason == .harnessConfinement(.readOnly))
        store.setAccessMode(nil)
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        let params = try startParams(start)
        #expect(params.harness == "codex")
        #expect(params.modelProvider.isEmpty && params.model.isEmpty && params.reasoningEffort.isEmpty)
        #expect(params.launchOverrides == nil)
        #expect(!params.manager)
        #expect(!params.projectManager)
        #expect(start.handlerParams["manager"] == nil)
        #expect(start.handlerParams["projectManager"] == nil)
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }
}
