import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
func makeStore(_ hub: LaunchHub, persistence: any Persistence = InMemoryPersistence()) -> LaunchStore {
    LaunchStore(session: hub.session, persistence: persistence, encodeFirstMessage: testFirstMessage)
}

/// Starts `store.run()` and answers the reads a new connection makes on the
/// hub's own machine.
@MainActor
func running(
    _ store: LaunchStore,
    _ hub: LaunchHub,
    projects: [String] = [],
    models: [ModelDescriptor] = []
) async throws -> Task<Void, Never> {
    let task = Task { await store.run() }
    try await hub.answer("evener/projects/recent", projectList(projects))
    try await hub.answer("model/list", try modelList(models))
    await eventually { !store.loadingModels }
    return task
}

/// Answers that a hub run by `run()` needs and the test does not look at.
let quietRun = [
    "evener/host/list": #"{"hosts":[]}"#,
    "evener/launch/resolve": "{}",
    "evener/git/head": "{}",
]

/// A failed harness launch's diagnostic, as the hub sends it in a start's
/// error data.
private let harnessDiagnosticJSON =
    #"{"id":"diag-1","class":"exited","headline":"HEADLINE-MARKER","nextStep":"NEXT-STEP-MARKER"}"#

func createdRef(_ outcome: LaunchOutcome) -> String? {
    if case .created(let thread) = outcome { return thread.evener.ref }
    return nil
}

/// The start the form sent, as the hub's handler would read it.
func startParams(_ request: LaunchHub.Request) throws -> ThreadStartParams {
    try request.params(as: ThreadStartParams.self)
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct LaunchStoreTests {
    @Test func typingSavesOffTheMainThreadAndRetiringFencesTheLastPrompt() async throws {
        let hub = try LaunchHub()
        let entered = DispatchSemaphore(value: 0)
        let resume = DispatchSemaphore(value: 0)
        defer { resume.signal() }
        let storage = FlakyPersistence { value in
            guard let record = value as? SavedLaunchDraft, record.importedAttachments == nil else { return false }
            if record.draft.prompt == "edit 1" {
                entered.signal()
                #expect(resume.wait(timeout: .now() + 5) == .success)
            }
            return Thread.isMainThread
        }
        let store = makeStore(hub, persistence: storage)
        let image = ComposerAttachment(marker: 1, kind: .image, mediaType: "image/png", data: Data([1, 2]), name: "sample.png")
        try store.acceptShare(id: UUID(), text: "", attachments: [image])
        store.setPrompt("first", replacing: NSRange(location: 0, length: 0), typing: true)
        try #require(store.storageProblem == nil)
        let key = LaunchStore.draftKey(hubID: hub.session.hub.id)
        try await settled("the typed prompt reached storage") {
            (try? storage.load(SavedLaunchDraft.self, forKey: key))?.draft.prompt == "first"
        }
        store.setPrompt("edit 1", typing: true)
        try await settled("a prompt write is in progress") { entered.wait(timeout: .now()) == .success }
        // A form update that leaves the snapshot unchanged must not join the write.
        store.setAccessMode(store.accessMode)
        for i in 2...10 { store.setPrompt("edit \(i)", typing: true) }
        #expect(store.prompt == "edit 10")
        store.setPrompt("first", typing: true)
        resume.signal()
        store.retire()
        let reopened = makeStore(hub, persistence: storage)
        #expect(reopened.prompt == "first")
        #expect(reopened.attachments.map(\.data) == [image.data])
        await hub.shutDown()
    }

    // MARK: Starting

    @Test func aReopenedLaunchSendsOnlyTheSelectedOccurrenceAndTranslatesOnlyTheStagedAnchor() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let storage = InMemoryPersistence()
        let store = LaunchStore(session: hub.session, persistence: storage)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("📦 [image 1] /tools:status then /tools:sta")
        let completion = try #require(store.prompt.range(of: "/tools:sta", options: .backwards))
        store.insertSelection(.command("tools:status"), replacing: completion, with: "/tools:status")
        let staging = store.prepareAttachment(insertingAt: { $0.startIndex..<$0.startIndex }) {
            ComposerAttachment(marker: 0, kind: .image, mediaType: "image/png", data: Data([1, 2, 3]), name: "proof.png")
        }
        try await staging.value
        store.retire()

        let reopened = LaunchStore(session: hub.session, persistence: storage)
        #expect(reopened.promptAttachmentAnchors.map(\.offset) == [0])
        #expect(reopened.promptMentions == store.promptMentions)
        let starting = Task { await reopened.start() }
        let request = try await hub.request("thread/start")
        let input = try startParams(request).input
        let prompt = "(attached image 1: proof.png) 📦 [image 1] /tools:status then /tools:status"
        let selected = try #require(prompt.range(of: "/tools:status", options: .backwards))
        #expect(input.first?.text == prompt)
        #expect(input.first?.mentions == [InputMention(kind: "command", name: "tools:status", offset: NSRange(selected, in: prompt).location)])
        #expect(input.filter { $0.type == InputItemTypeValue.image }.map(\.data) == [Data([1, 2, 3])])
        #expect(input.filter { $0.type == InputItemTypeValue.command }.map(\.name) == ["tools:status"])
        hub.reply(request, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }

    @Test func launchCatalogUsesProspectivePluginsAndStagesInvocationsInTheFirstTurn() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let storage = InMemoryPersistence()
        let store = makeStore(hub, persistence: storage)
        await store.setCwd("/source", refresh: false)
        store.selectPlugins(["tools"])
        let loading = Task { try await store.slashCatalog() }
        let request = try await hub.request("evener/spawn/slashCatalog")
        let catalog = try request.params(as: SpawnSlashCatalogParams.self)
        #expect(catalog.cwd == "/source")
        #expect(catalog.launchOverrides?.enabledPlugins == ["tools"])
        hub.reply(request, #"{"skills":[{"name":"triage","available":true,"userInvocable":true},{"name":"hidden"}],"commands":[{"name":"status","source":"plugin","pluginName":"tools"}]}"#)
        let options = try await loading.value
        #expect(options == [.skill("triage"), .command("tools:status")])
        for option in options { store.toggleSelection(option) }
        let reopened = makeStore(hub, persistence: storage)
        let starting = Task { await reopened.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).input == [InputItem(type: "skill", name: "triage"), InputItem(type: "command", name: "tools:status")])
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }

    @Test func startsWithSavedManagerHarnessAndAnExplicitEmptyPluginList() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let storage = InMemoryPersistence()
        let store = makeStore(hub, persistence: storage)
        await store.setCwd("/project", refresh: false)
        let load = Task { try await store.loadHarnesses() }
        try await hub.answer("evener/harnesses/list", #"{"data":[{"id":"work","kind":"evener","fileInput":true}]}"#)
        try await load.value
        await store.selectHarness("work")
        store.setManagerChoice(.allProjects)
        #expect(store.managerChoice == .allProjects)
        store.selectPlugins([])
        store.setPrompt("hello")
        let reopened = makeStore(hub, persistence: storage)
        let starting = Task { await reopened.start() }
        let request = try await hub.request("thread/start")
        let params = try startParams(request)
        #expect(params.harness == "work")
        #expect(params.manager)
        #expect(!params.projectManager)
        #expect(request.handlerParams["projectManager"] == nil)
        #expect(params.launchOverrides?.enabledPlugins == [])
        hub.reply(request, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }

    @Test(arguments: [
        (ManagerChoice.off, false, false),
        (ManagerChoice.allProjects, true, false),
        (ManagerChoice.thisProject, true, true),
    ])
    func aStartSendsTheManagerChoiceOnlyWhenChosen(
        choice: ManagerChoice, manager: Bool, projectManager: Bool
    ) async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("hello")
        store.setManagerChoice(choice)
        #expect(store.managerChoice == choice)
        #expect(store.manager == manager)
        #expect(store.projectManager == projectManager)
        #expect(store.startsAsManager == manager)
        #expect(store.startsAsProjectManager == projectManager)

        let starting = Task { await store.start() }
        let request = try await hub.request("thread/start")
        let params = try startParams(request)
        #expect(params.manager == manager)
        #expect(params.projectManager == projectManager)
        #expect(request.handlerParams["manager"] == (manager ? .bool(true) : nil))
        #expect(request.handlerParams["projectManager"] == (projectManager ? .bool(true) : nil))
        hub.reply(request, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }

    @Test(arguments: [
        (nil, nil, ManagerChoice.off),
        (false, false, ManagerChoice.off),
        (false, true, ManagerChoice.off),
        (nil, true, ManagerChoice.off),
        (true, nil, ManagerChoice.allProjects),
        (true, false, ManagerChoice.allProjects),
        (true, true, ManagerChoice.thisProject),
    ] as [(Bool?, Bool?, ManagerChoice)])
    func savedManagerFlagsRestoreToOneChoice(
        manager: Bool?, projectManager: Bool?, choice: ManagerChoice
    ) throws {
        let hub = try LaunchHub()
        let persistence = InMemoryPersistence()
        try persistence.save(
            SavedLaunchDraft(
                draft: LaunchDraft(
                    source: LaunchHost.local, cwd: "", prompt: "hello", attachments: [], model: nil, reasoning: "",
                    accessMode: nil, harness: nil, manager: manager, projectManager: projectManager),
                unconfirmed: false, clientMutationId: nil),
            forKey: LaunchStore.draftKey(hubID: hub.session.hub.id))
        let store = makeStore(hub, persistence: persistence)
        #expect(store.managerChoice == choice)
        #expect(store.manager == (choice != .off))
        #expect(store.projectManager == (choice == .thisProject))
        #expect(store.startsAsManager == (choice != .off))
        #expect(store.startsAsProjectManager == (choice == .thisProject))
    }

    @Test func managerChoiceTravelsWithTheDraftAndNeverBecomesAStickyDefault() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let persistence = InMemoryPersistence()
        let store = makeStore(hub, persistence: persistence)
        await store.setCwd("/project", refresh: false)
        store.setManagerChoice(.thisProject)
        #expect(store.manager && store.projectManager && store.managerChoice == .thisProject)

        // The saved draft keeps the choice.
        let reopened = makeStore(hub, persistence: persistence)
        #expect(reopened.manager && reopened.projectManager && reopened.managerChoice == .thisProject)

        // Each choice replaces the last: no scope rides without Manager, and
        // every choice clears the parts it does not choose.
        for next in [ManagerChoice.off, .allProjects, .thisProject, .off, .allProjects] {
            reopened.setManagerChoice(next)
            #expect(reopened.managerChoice == next)
            #expect(reopened.manager == (next != .off))
            #expect(reopened.projectManager == (next == .thisProject))
        }

        // A draft saved with only the project flag keeps no Manager authority.
        let key = LaunchStore.draftKey(hubID: hub.session.hub.id)
        try persistence.save(
            SavedLaunchDraft(
                draft: LaunchDraft(
                    source: LaunchHost.local, cwd: "/project", prompt: "", attachments: [], model: nil, reasoning: "",
                    accessMode: nil, harness: nil, manager: false, projectManager: true),
                unconfirmed: false, clientMutationId: nil), forKey: key)
        let invalid = makeStore(hub, persistence: persistence)
        #expect(!invalid.manager && !invalid.projectManager && invalid.managerChoice == .off)

        // A successful start clears both for the next New session.
        reopened.setManagerChoice(.thisProject)
        reopened.setPrompt("hello")
        #expect(reopened.manager && reopened.projectManager && reopened.managerChoice == .thisProject)
        let starting = Task { await reopened.start() }
        let request = try await hub.request("thread/start")
        let params = try startParams(request)
        #expect(params.manager && params.projectManager)
        hub.reply(request, startedThread())
        #expect(createdRef(await starting.value) != nil)
        #expect(!reopened.manager && !reopened.projectManager && reopened.managerChoice == .off)

        // The remembered setup opens Off, never with the previous choice.
        reopened.setManagerChoice(.thisProject)
        await reopened.setCwd("/project", refresh: false)
        await reopened.applySetup(LaunchSetup(host: LaunchHost.local, cwd: "/project", model: nil, effort: "", accessMode: nil))
        #expect(!reopened.manager && !reopened.projectManager && reopened.managerChoice == .off)
        await hub.shutDown()
    }

    @Test func startsOnceWithHubDefaultsAndKeepsThePromptExactly() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        store.setPrompt("  hello\n ")
        Task { await store.setCwd(" /project ") }
        _ = try await hub.request("model/list")

        let starting = Task { await store.start() }
        await eventually { store.submitting }
        #expect(await store.start() == .blocked)

        let start = try await hub.request("thread/start")
        #expect(try startParams(start) == ThreadStartParams(cwd: "/project", input: [InputItem(type: "text", text: "  hello\n ")]))
        #expect(start.handlerParams["model"] == nil)
        #expect(start.handlerParams["source"] == nil)
        #expect(start.handlerParams["clientMutationId"] == nil)
        #expect(start.handlerParams["launchOverrides"] == nil)
        hub.reply(start, startedThread("canonical/t"))
        #expect(createdRef(await starting.value) == "canonical/t")
        try await hub.settle()
        #expect(hub.sentCount("thread/start") == 1)
        await hub.shutDown()
    }

    @Test func sendsTheChosenModelEffortAndAccess() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let loading = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await loading.value
        store.selectModel(modelA)
        store.setReasoning("high")
        store.setAccessMode(.readOnly)
        store.setPrompt("go")

        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        let params = try startParams(start)
        #expect(params.model == "a")
        #expect(params.modelProvider == "p")
        #expect(params.reasoningEffort == "high")
        #expect(params.launchOverrides == LaunchConfigLayer(sandbox: AccessMode.readOnly.rawValue))
        #expect(start.handlerParams["launchOverrides"] == ["sandbox": "read-only"])
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) == "local:t")
        await hub.shutDown()
    }

    @Test func sendsAttachmentsAfterTheTextAndStartsOnAttachmentsAlone() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/project", refresh: false)
        let image = InputItem(type: "image", mediaType: "image/png", data: Data([1, 2, 3]), metadata: ["marker": "1"])
        store.setAttachments([image])
        store.setPrompt("  ")
        #expect(store.startBlockReason == nil)

        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).input == [image])
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) == "local:t")
        #expect(store.attachments.isEmpty)
        await hub.shutDown()
    }

    @Test func needsAFirstMessage() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/project", refresh: false)
        #expect(store.startBlockReason == .needsPrompt)
        #expect(await store.start() == .blocked)
        try await hub.settle()
        #expect(hub.sentCount("thread/start") == 0)
        await hub.shutDown()
    }

    @Test func keepsTheInputAndSaysAFailedStartMayHaveRunWithoutRetrying() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("keep me")
        let starting = Task { await store.start() }
        hub.fail(try await hub.request("thread/start"), code: -32000, message: "lost reply")
        #expect(await starting.value == .failed)
        #expect(store.cwd == "/project")
        #expect(store.prompt == "keep me")
        #expect(!store.submitting)
        #expect(store.problem == .uncertain(hubMessage: "lost reply", retrySafe: false))
        #expect(store.startMayRepeat)
        try await hub.settle()
        #expect(hub.sentCount("thread/start") == 1)
        await hub.shutDown()
    }

    @Test func aStartCutOffByALostConnectionIsUncertainAndHeld() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        _ = try await hub.request("thread/start")
        try #require(hub.session.connectionState.isReady)
        try await hub.reconnect()
        #expect(await starting.value == .failed)
        #expect(store.problem == .uncertain(hubMessage: nil, retrySafe: false))
        #expect(store.startMayRepeat)
        await hub.shutDown()
    }

    @Test func startsWithNoHarnessAndNoModelFields() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let loading = Task { await store.loadMetadata() }
        try await hub.answer("evener/projects/recent", projectList(["/project"]))
        await loading.value
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        let keys = Set(start.handlerParams.objectKeys)
        #expect(keys == ["cwd", "input"])
        hub.reply(start, startedThread())
        _ = await starting.value
        #expect(hub.sentCount("evener/harnesses/list") == 0)
        await hub.shutDown()
    }

    // MARK: Models and projects

    @Test func movingProjectResetsChoicesAndDropsObsoleteModelLists() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let first = Task { await store.setCwd("/one") }
        let firstRead = try await hub.request("model/list")
        let second = Task { await store.setCwd("/two") }
        try await hub.answer("model/list", try modelList([modelA]))
        await second.value
        store.selectModel(modelA)
        store.setReasoning("high")
        #expect(store.reasoning == "high")

        let third = Task { await store.setCwd("/three") }
        let thirdRead = try await hub.request("model/list")
        #expect(store.model == nil)
        #expect(store.reasoning == "")
        #expect(store.models.isEmpty)

        hub.reply(firstRead, try modelList([modelA]))
        await first.value
        #expect(store.models.isEmpty)
        #expect(try thirdRead.params(as: ModelListParams.self) == ModelListParams(cwd: "/three"))
        hub.reply(thirdRead, try modelList([modelB]))
        await third.value
        store.selectModel(modelA)
        #expect(store.model == nil)
        store.selectModel(store.models.first)
        store.setReasoning("high")
        #expect(store.reasoning == "")
        await hub.shutDown()
    }

    @Test func keepsChoicesWhenTheSameProjectIsChosenAgain() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let initial = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await initial.value
        store.selectModel(modelA)
        store.setReasoning("high")
        let again = Task { await store.loadModels(refresh: true) }
        try await hub.answer("model/list", try modelList([modelA]))
        await again.value
        #expect(store.model == modelA)
        #expect(store.reasoning == "high")
        // The list on screen already answers for the same place.
        await store.setCwd("/project")
        #expect(store.model == modelA)
        await hub.shutDown()
    }

    @Test func aProjectsFailureLastsUntilAProjectsReadSucceeds() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let metadata = Task { await store.loadMetadata() }
        hub.fail(try await hub.request("evener/projects/recent"))
        await metadata.value
        #expect(store.projectsFailed)
        let models = Task { await store.loadModels() }
        try await hub.answer("model/list", try modelList([modelA]))
        await models.value
        #expect(store.projectsFailed)
        let retry = Task { await store.loadMetadata() }
        try await hub.answer("evener/projects/recent", projectList(["/project"]))
        await retry.value
        #expect(!store.projectsFailed)
        #expect(store.projects == ["/project"])
        await hub.shutDown()
    }

    @Test func aModelsFailureLastsUntilAModelsReadSucceeds() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let models = Task { await store.loadModels() }
        hub.fail(try await hub.request("model/list"))
        await models.value
        #expect(store.modelsFailed)
        let metadata = Task { await store.loadMetadata() }
        try await hub.answer("evener/projects/recent", projectList([]))
        await metadata.value
        #expect(store.modelsFailed)
        let retry = Task { await store.loadModels() }
        try await hub.answer("model/list", try modelList([modelA]))
        await retry.value
        #expect(!store.modelsFailed)
        await hub.shutDown()
    }

    @Test func aChosenModelTheHostCouldNotListHoldsStart() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let loading = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await loading.value
        store.selectModel(modelA)
        store.setPrompt("go")
        let failing = Task { await store.loadModels(refresh: true) }
        hub.fail(try await hub.request("model/list"))
        await failing.value
        #expect(store.modelsFailed)
        #expect(store.model == modelA)
        #expect(store.startBlockReason == .modelUnconfirmed(modelA))
        #expect(await store.start() == .blocked)
        // The hub's default model still starts.
        store.selectModel(nil)
        #expect(store.startBlockReason == nil)
        await hub.shutDown()
    }

    @Test func keepsTheModelAndEffortARefreshStillOffers() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let initial = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await initial.value
        store.selectModel(modelA)
        store.setReasoning("high")
        store.setPrompt("go")

        let refresh = Task { await store.loadModels(refresh: true) }
        let read = try await hub.request("model/list")
        #expect(await store.start() == .blocked)
        hub.reply(read, try modelList([modelA]))
        await refresh.value
        #expect(store.model == modelA)
        #expect(store.reasoning == "high")

        var lowOnly = modelA
        lowOnly.reasoningEffortLevels = ["low"]
        let changed = Task { await store.loadModels(refresh: true) }
        try await hub.answer("model/list", try modelList([lowOnly]))
        await changed.value
        #expect(store.model?.model == "a")
        #expect(store.reasoning == "")

        let removed = Task { await store.loadModels(refresh: true) }
        try await hub.answer("model/list", try modelList([]))
        await removed.value
        #expect(store.model == nil)
        await hub.shutDown()
    }

    @Test func refreshesALoadedModelListInPlace() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let initial = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await initial.value
        store.selectModel(modelA)
        store.setReasoning("high")

        let refresh = Task { await store.refreshModels() }
        let read = try await hub.request("model/list")
        #expect(!store.loadingModels)
        #expect(store.models == [modelA])
        hub.reply(read, try modelList([modelA, modelB]))
        await refresh.value
        #expect(store.models == [modelA, modelB])
        #expect(store.model == modelA)
        #expect(store.reasoning == "high")
        #expect(!store.modelsFailed)

        let failed = Task { await store.refreshModels() }
        hub.fail(try await hub.request("model/list"))
        await failed.value
        #expect(store.models == [modelA, modelB])
        #expect(!store.modelsFailed)
        #expect(!store.loadingModels)
        await hub.shutDown()
    }

    @Test func aRefreshedListLeavesAStartingFormAloneAndIsReadAgainAfter() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let initial = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await initial.value
        store.selectModel(modelA)
        store.setReasoning("high")
        store.setPrompt("go")

        let refresh = Task { await store.refreshModels() }
        let read = try await hub.request("model/list")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        hub.reply(read, try modelList([]))
        await refresh.value
        #expect(store.model == modelA)
        #expect(store.reasoning == "high")
        #expect(store.models == [modelA])
        // An announcement while the start is out reads nothing now.
        await store.refreshModels()
        try await hub.settle()
        #expect(hub.sentCount("model/list") == 2)

        hub.fail(start)
        #expect(await starting.value == .failed)
        _ = try await hub.request("model/list")
        #expect(hub.sentCount("model/list") == 3)
        await hub.shutDown()
    }

    @Test func readsTheListAgainAfterALoadWhenAnAnnouncementArrivedDuringIt() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let initial = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await initial.value
        let load = Task { await store.loadModels(refresh: true) }
        let read = try await hub.request("model/list")
        await store.refreshModels()
        try await hub.settle()
        #expect(hub.sentCount("model/list") == 2)
        hub.reply(read, try modelList([modelA]))
        await load.value
        try await hub.answer("model/list", try modelList([modelA, modelB]))
        await eventually { store.models == [modelA, modelB] }
        await hub.shutDown()
    }

    @Test func readsTheListAgainAfterAStartWhenAnAnnouncementArrivedDuringIt() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let initial = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await initial.value
        store.setPrompt("go")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        await store.refreshModels()
        try await hub.settle()
        #expect(hub.sentCount("model/list") == 1)
        hub.fail(start)
        _ = await starting.value
        _ = try await hub.request("model/list")
        #expect(hub.sentCount("model/list") == 2)
        await hub.shutDown()
    }

    @Test func refreshesNothingBeforeTheListIsLoaded() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        Task { await store.setCwd("/project") }
        _ = try await hub.request("model/list")
        await store.refreshModels()
        try await hub.settle()
        #expect(hub.sentCount("model/list") == 1)
        await hub.shutDown()
    }

    @Test func keepsTheHostsRecentModelsWithItsListAndDropsBothWhenTheFormMoves() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let loading = Task { await store.setCwd("/project") }
        let diagnostic = ModelListDiagnostic(provider: "third", message: "ERR_AUTH")
        let catalog = ModelListResponse(data: [modelA, modelB], diagnostics: [diagnostic], recent: [modelB])
        try await hub.answer("model/list", wireJSON(catalog))
        await loading.value
        #expect(store.modelCatalog == catalog)
        let moving = Task { await store.changeHost("paradise-park") }
        await eventually { store.source == "paradise-park" }
        #expect(store.modelCatalog == ModelListResponse())
        try await hub.answer("evener/host/request", forwarded: "evener/path/validate", #"{"path":"/project","valid":true}"#)
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([modelA]))
        await moving.value
        #expect(store.modelCatalog == ModelListResponse(data: [modelA]))
        await hub.shutDown()
    }

    // MARK: Hosts

    @Test func readsAnotherHostsProjectsAndModelsThroughTheHubAndStartsThere() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let moving = Task { await store.changeHost("paradise-park") }
        let recent = try await hub.request("evener/host/request", forwarded: "evener/projects/recent")
        #expect(recent.host == "paradise-park")
        hub.reply(recent, projectList(["/Users/jesse/git/evener"]))
        await eventually { store.cwd == "/Users/jesse/git/evener" }
        #expect(store.hostMove == nil)
        let models = try await hub.request("evener/host/request", forwarded: "model/list")
        #expect(try models.params(as: ModelListParams.self) == ModelListParams(cwd: "/Users/jesse/git/evener"))
        hub.reply(models, try modelList([modelA]))
        await moving.value

        store.setPrompt("go")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        let params = try startParams(start)
        #expect(params.cwd == "/Users/jesse/git/evener")
        #expect(params.source == "paradise-park")
        hub.reply(start, startedThread("paradise-park:t"))
        #expect(createdRef(await starting.value) == "paradise-park:t")
        await hub.shutDown()
    }

    @Test func projectLaunchUsesTheNamedHostAndPreservesThePrompt() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/src/local", refresh: false)
        store.setPrompt("project launch")
        #expect(store.selectProject("/src/remote", on: "paradise-park"))
        await store.open()
        #expect(store.prompt == "project launch")
        #expect(store.hostMove == nil)
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        let params = try startParams(start)
        #expect(params.cwd == "/src/remote")
        #expect(params.source == "paradise-park")
        hub.reply(start, startedThread("paradise-park:t"))
        #expect(createdRef(await starting.value) == "paradise-park:t")
        await hub.shutDown()
    }

    @Test func keepsTheProjectTheNewHostHasAndMovesItWithANoteWhenItDoesNot() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/home/jesse/git/evener", refresh: false)
        let kept = Task { await store.changeHost("paradise-park") }
        let validate = try await hub.request("evener/host/request", forwarded: "evener/path/validate")
        #expect(try validate.params(as: PathValidateParams.self) == PathValidateParams(path: "/home/jesse/git/evener", kind: "dir"))
        hub.reply(validate, #"{"path":"/home/jesse/git/evener","valid":true}"#)
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList(["/Users/jesse/git/docs"]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([modelA]))
        await kept.value
        #expect(store.cwd == "/home/jesse/git/evener")
        #expect(store.hostMove == nil)

        let moved = Task { await store.changeHost(LaunchHost.local) }
        try await hub.answer("evener/path/validate", #"{"path":"/home/jesse/git/evener","valid":false}"#)
        try await hub.answer("evener/projects/recent", projectList(["/home/jesse/git/docs"]))
        try await hub.answer("model/list", try modelList([modelA]))
        await moved.value
        #expect(store.cwd == "/home/jesse/git/docs")
        #expect(store.hostMove == .projectChanged(from: "evener", to: "docs"))
        await hub.shutDown()
    }

    @Test func keepsTheProjectWhenTheNewHostCannotSayWhetherItHasIt() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/home/jesse/git/evener", refresh: false)
        let moving = Task { await store.changeHost("paradise-park") }
        hub.fail(try await hub.request("evener/host/request", forwarded: "evener/path/validate"))
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList(["/Users/jesse/git/docs"]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([]))
        await moving.value
        #expect(store.cwd == "/home/jesse/git/evener")
        #expect(store.hostMove == nil)
        await hub.shutDown()
    }

    @Test func dropsAnswersForTheHostItJustLeft() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let leaving = Task { await store.changeHost("paradise-park") }
        let staleRecent = try await hub.request("evener/host/request", forwarded: "evener/projects/recent")
        let arriving = Task { await store.changeHost(LaunchHost.local) }
        try await hub.answer("evener/projects/recent", projectList(["/home/jesse/git/evener"]))
        try await hub.answer("model/list", try modelList([modelA]))
        await arriving.value
        hub.reply(staleRecent, projectList(["/Users/jesse/git/elsewhere"]))
        await leaving.value
        #expect(store.source == LaunchHost.local)
        #expect(store.cwd == "/home/jesse/git/evener")
        #expect(store.projects == ["/home/jesse/git/evener"])
        try await hub.settle()
        #expect(hub.sentCount("evener/host/request", forwarded: "model/list") == 0)
        await hub.shutDown()
    }

    @Test func choosingAProjectDropsTheHostChangeNote() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/home/jesse/git/evener", refresh: false)
        let moving = Task { await store.changeHost("paradise-park") }
        try await hub.answer("evener/host/request", forwarded: "evener/path/validate", #"{"valid":false}"#)
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList(["/Users/jesse/git/docs"]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([]))
        await moving.value
        #expect(store.hostMove != nil)
        await store.setCwd("/Users/jesse/git/evener", refresh: false)
        #expect(store.hostMove == nil)
        await hub.shutDown()
    }

    @Test func keepsTheNewHostsProjectsWhenTheOldHostsListAnswersLate() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let metadata = Task { await store.loadMetadata() }
        let staleRecent = try await hub.request("evener/projects/recent")
        let moving = Task { await store.changeHost("paradise-park") }
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList(["/Users/jesse/git/evener"]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([modelA]))
        await moving.value
        hub.reply(staleRecent, projectList(["/home/jesse/git/evener"]))
        await metadata.value
        #expect(store.projects == ["/Users/jesse/git/evener"])
        await hub.shutDown()
    }

    @Test func wontStartWhileAHostChangeIsStillPlacingTheProject() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/home/jesse/git/evener", refresh: false)
        store.setPrompt("go")
        let moving = Task { await store.changeHost("paradise-park") }
        let validate = try await hub.request("evener/host/request", forwarded: "evener/path/validate")
        #expect(store.movingHost)
        #expect(store.startBlockReason == .waiting)
        #expect(await store.start() == .blocked)
        hub.reply(validate, #"{"valid":false}"#)
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList(["/Users/jesse/git/docs"]))
        await eventually { !store.movingHost }
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([modelA]))
        await moving.value
        #expect(hub.sentCount("thread/start") == 0)
        await hub.shutDown()
    }

    @Test func keepsAProjectChosenWhileAHostChangeWasStillAnswering() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let moving = Task { await store.changeHost("paradise-park") }
        let recent = try await hub.request("evener/host/request", forwarded: "evener/projects/recent")
        await store.setCwd("/Users/jesse/git/mine", refresh: false)
        hub.reply(recent, projectList(["/Users/jesse/git/evener"]))
        await moving.value
        #expect(store.source == "paradise-park")
        #expect(store.cwd == "/Users/jesse/git/mine")
        #expect(store.hostMove == nil)
        #expect(store.projects == ["/Users/jesse/git/evener"])
        #expect(!store.movingHost)
        await hub.shutDown()
    }

    @Test func aHostChangeCutOffByALostConnectionKeepsTheProject() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/Users/jesse/git/evener", refresh: false)
        let moving = Task { await store.changeHost("paradise-park") }
        _ = try await hub.request("evener/host/request", forwarded: "evener/path/validate")
        _ = try await hub.request("evener/host/request", forwarded: "evener/projects/recent")
        try await hub.reconnect()
        let models = try await hub.request("evener/host/request", forwarded: "model/list")
        hub.reply(models, try modelList([]))
        await moving.value
        #expect(store.cwd == "/Users/jesse/git/evener")
        #expect(store.hostMove == nil)
        #expect(!store.movingHost)
        await hub.shutDown()
    }

    @Test func pollsTheHubsHostsAndOffersAHostOnlyWhenThereIsOne() async throws {
        let hub = try LaunchHub(auto: ["evener/launch/resolve": "{}", "evener/git/head": "{}"])
        await hub.connect()
        let pollClock = ManualClock()
        let store = LaunchStore(
            session: hub.session,
            persistence: InMemoryPersistence(),
            encodeFirstMessage: testFirstMessage,
            clock: pollClock
        )
        #expect(store.hosts == nil)
        #expect(!store.offersHostChoice)
        let run = Task { await store.run() }
        try await hub.answer("evener/host/list", #"{"hosts":[]}"#)
        await eventually { store.hosts != nil }
        #expect(!store.offersHostChoice)

        // Nothing is read again until two seconds pass.
        await pollClock.waitForSleeper()
        pollClock.advance(by: .seconds(1))
        try await hub.settle()
        #expect(hub.sentCount("evener/host/list") == 1)
        pollClock.advance(by: .seconds(1))
        try await hub.answer(
            "evener/host/list",
            #"{"hosts":[{"name":"paradise-park","attached":true},{"name":"gone","removed":true}]}"#
        )
        await eventually { store.offersHostChoice }
        #expect(store.hosts?.map(\.name) == ["paradise-park"])

        // A failed read keeps the rows.
        await pollClock.waitForSleeper()
        pollClock.advance(by: .seconds(2))
        hub.fail(try await hub.request("evener/host/list"))
        await pollClock.waitForSleeper()
        #expect(store.hosts?.map(\.name) == ["paradise-park"])

        let moving = Task { await store.changeHost("paradise-park") }
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([]))
        await moving.value
        #expect(store.hostReach == .connected)
        run.cancel()
        await hub.shutDown()
    }

    @Test func holdsStartOnAnOfflineHost() async throws {
        let hub = try LaunchHub(auto: quietRun.merging(["evener/host/list": #"{"hosts":[{"name":"paradise-park"}]}"#]) { $1 })
        await hub.connect()
        let store = makeStore(hub)
        let run = try await running(store, hub)
        await eventually { store.hosts != nil }
        let moving = Task { await store.changeHost("paradise-park") }
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList(["/srv"]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([]))
        await moving.value
        store.setPrompt("go")
        #expect(store.hostReach == .offline)
        #expect(store.startBlockReason == .hostOffline)
        run.cancel()
        await hub.shutDown()
    }

    // MARK: Setups and opening

    @Test func appliesASetupAndSettlesItsModelAgainstTheHostsList() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let applying = Task {
            await store.applySetup(LaunchSetup(
                host: LaunchHost.local,
                cwd: "/project",
                model: LaunchModelChoice(provider: "p", model: "a"),
                effort: "high",
                accessMode: .readOnly
            ))
        }
        let read = try await hub.request("model/list")
        #expect(store.cwd == "/project")
        #expect(store.reasoning == "high")
        #expect(store.accessMode == .readOnly)
        hub.reply(read, try modelList([modelA]))
        await applying.value
        #expect(store.model == modelA)
        #expect(store.reasoning == "high")
        await hub.shutDown()
    }

    @Test func readsTheProjectsOfTheHostAnAppliedSetupNamesDroppingTheOldHostsAtOnce() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let metadata = Task { await store.loadMetadata() }
        try await hub.answer("evener/projects/recent", projectList(["/home/jesse/git/evener"]))
        await metadata.value
        #expect(store.projects == ["/home/jesse/git/evener"])
        let applying = Task {
            await store.applySetup(LaunchSetup(host: "paradise-park", cwd: "/Users/jesse/git/evener", model: nil, effort: "", accessMode: nil))
        }
        let recent = try await hub.request("evener/host/request", forwarded: "evener/projects/recent")
        #expect(store.projects.isEmpty)
        hub.reply(recent, projectList(["/Users/jesse/git/evener"]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([modelA]))
        await applying.value
        #expect(store.projects == ["/Users/jesse/git/evener"])
        await hub.shutDown()
    }

    @Test func dropsAModelListForThePlaceTheFormLeftWhenASetupIsApplied() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let stale = Task { await store.setCwd("/one") }
        let staleRead = try await hub.request("model/list")
        let applying = Task {
            await store.applySetup(LaunchSetup(host: LaunchHost.local, cwd: "/two", model: nil, effort: "", accessMode: nil))
        }
        let read = try await hub.request("model/list")
        hub.reply(staleRead, try modelList([ModelDescriptor(provider: "stale", model: "old")]))
        await stale.value
        #expect(store.models.isEmpty)
        hub.reply(read, try modelList([modelA]))
        await applying.value
        #expect(store.models == [modelA])
        await hub.shutDown()
    }

    @Test func opensAnEmptyFormOnTheLastRememberedStart() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        let first = makeStore(hub, persistence: persistence)
        let loading = Task { await first.setCwd("/Users/jesse/git/evener") }
        try await hub.answer("model/list", try modelList([modelA]))
        await loading.value
        first.selectModel(modelA)
        first.setReasoning("high")
        first.setAccessMode(.restricted)
        first.setPrompt("go")
        let starting = Task { await first.start() }
        try await hub.answer("thread/start", startedThread())
        _ = await starting.value

        let reopened = makeStore(hub, persistence: persistence)
        let opening = Task { await reopened.open() }
        try await hub.answer("model/list", try modelList([modelA]))
        await opening.value
        #expect(reopened.source == LaunchHost.local)
        #expect(reopened.cwd == "/Users/jesse/git/evener")
        #expect(reopened.model == modelA)
        #expect(reopened.reasoning == "high")
        #expect(reopened.accessMode == .restricted)
        #expect(reopened.prompt == "")
        await hub.shutDown()
    }

    @Test func leavesADraftWithAProjectOrAPromptOrAnAttachmentAsItStands() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let drafts: [(LaunchStore) async -> Void] = [
            { await $0.setCwd("/home/jesse/git/docs", refresh: false) },
            { $0.setPrompt("fix the flaky test") },
            { $0.setAttachments([InputItem(type: "image", mediaType: "image/png", data: Data([1]))]) },
        ]
        for makeDraft in drafts {
            let persistence = InMemoryPersistence()
            try LaunchMemory(hubID: hub.session.hub.id, persistence: persistence).recordStart(
                LaunchSetup(host: "paradise-park", cwd: "/Users/jesse/git/evener", model: nil, effort: "", accessMode: nil)
            )
            let store = makeStore(hub, persistence: persistence)
            await makeDraft(store)
            let source = store.source
            let cwd = store.cwd
            await store.open()
            #expect(store.source == source)
            #expect(store.cwd == cwd)
        }
        try await hub.settle()
        #expect(hub.sentCount("evener/host/request") == 0)
        await hub.shutDown()
    }

    @Test(arguments: [false, true])
    func takesTheHubsMostRecentProjectWhenNothingWasEverStartedHere(shared: Bool) async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let storage = FlakyPersistence { value in
            if let record = value as? SavedLaunchDraft, record.draft.prompt == "typing" {
                #expect(!Thread.isMainThread)
            }
            return false
        }
        let store = makeStore(hub, persistence: storage)
        if shared { try store.acceptShare(id: UUID(), text: "Review this", attachments: []) }
        await store.open()
        #expect(store.cwd == "")
        let metadata = Task { await store.loadMetadata() }
        if !shared { store.setPrompt("typing", typing: true) }
        try await hub.answer("evener/projects/recent", projectList(["/home/jesse/git/evener", "/home/jesse/git/docs"]))
        // The project's own models are read, not the ones for no project.
        let models = try await hub.request("model/list")
        #expect(try models.params(as: ModelListParams.self) == ModelListParams(cwd: "/home/jesse/git/evener"))
        hub.reply(models, try modelList([]))
        await metadata.value
        #expect(store.cwd == "/home/jesse/git/evener")
        store.retire()
        let restored = makeStore(hub, persistence: storage)
        #expect(restored.cwd == store.cwd)
        #expect(restored.prompt == store.prompt)
        await hub.shutDown()
    }

    @Test func keepsAProjectChosenBeforeTheHubsRecentProjectsArrive() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.open()
        await store.setCwd("/home/jesse/git/docs", refresh: false)
        let metadata = Task { await store.loadMetadata() }
        try await hub.answer("evener/projects/recent", projectList(["/home/jesse/git/evener"]))
        await metadata.value
        #expect(store.cwd == "/home/jesse/git/docs")
        await hub.shutDown()
    }

    // MARK: Drafts

    @Test func restoresADraftsHostAndAnEmptyHostAsTheHubsOwnMachine() async throws {
        let hub = try LaunchHub()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        func saved(source: String) throws {
            try persistence.save(SavedLaunchDraft(
                draft: LaunchDraft(source: source, cwd: "/project", prompt: "", attachments: [], model: nil, reasoning: "", accessMode: nil),
                unconfirmed: false,
                clientMutationId: nil
            ), forKey: key)
        }
        try saved(source: "")
        #expect(makeStore(hub, persistence: persistence).source == LaunchHost.local)
        try saved(source: "paradise-park")
        let restored = makeStore(hub, persistence: persistence)
        #expect(restored.source == "paradise-park")
        restored.setPrompt("hello")
        let reread = try #require(try persistence.load(SavedLaunchDraft.self, forKey: key))
        #expect(reread.draft.source == "paradise-park")
        #expect(reread.draft.prompt == "hello")
    }

    @Test func draftsArePerHub() async throws {
        let hubA = try LaunchHub()
        let hubB = try LaunchHub()
        let persistence = InMemoryPersistence()
        let a = makeStore(hubA, persistence: persistence)
        let b = makeStore(hubB, persistence: persistence)
        a.setPrompt("keep A")
        b.setPrompt("keep B")
        #expect(makeStore(hubA, persistence: persistence).prompt == "keep A")
        #expect(makeStore(hubB, persistence: persistence).prompt == "keep B")
    }

    @Test func discardsTheSavedDraftAndEmptiesTheForm() async throws {
        let hub = try LaunchHub()
        let persistence = InMemoryPersistence()
        let store = makeStore(hub, persistence: persistence)
        await store.setCwd("/project", refresh: false)
        store.setAccessMode(.readOnly)
        store.setManagerChoice(.thisProject)
        store.setPrompt("throw me away", typing: true)
        store.discard()
        #expect(store.source == LaunchHost.local)
        #expect(store.cwd == "")
        #expect(store.prompt == "")
        #expect(store.attachments.isEmpty)
        #expect(store.model == nil)
        #expect(store.reasoning == "")
        #expect(store.accessMode == nil)
        #expect(!store.manager && !store.projectManager && store.managerChoice == .off)
        #expect(store.problem == nil)
        #expect(makeStore(hub, persistence: persistence).prompt == "")
    }

    @Test func anEmptiedFormNeitherOffersNorTakesTheProjectsOfTheHostItLeft() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let moving = Task { await store.changeHost("paradise-park") }
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList(["/Users/jesse/git/remote"]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([]))
        await moving.value
        #expect(store.projects == ["/Users/jesse/git/remote"])
        store.setPrompt("never mind")

        store.discard()
        #expect(store.source == LaunchHost.local)
        #expect(store.projects.isEmpty)
        await store.open()
        #expect(store.cwd == "")
        // The hub's own machine's projects are read, and its newest is taken.
        try await hub.answer("evener/projects/recent", projectList(["/home/jesse/git/evener"]))
        try await hub.answer("model/list", try modelList([]))
        await eventually { store.cwd == "/home/jesse/git/evener" && !store.loadingModels }
        #expect(store.projects == ["/home/jesse/git/evener"])
        await hub.shutDown()
    }

    @Test func savesTheEmptyFormOverTheDraftWhenTheDeviceWontDeleteIt() async throws {
        let hub = try LaunchHub()
        let persistence = FlakyPersistence()
        let store = makeStore(hub, persistence: persistence)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("throw me away")
        persistence.failRemoves(true)
        store.discard()
        #expect(store.cwd == "")
        let reopened = makeStore(hub, persistence: persistence)
        #expect(reopened.cwd == "")
        #expect(reopened.prompt == "")
    }

    @Test func aDraftThatCannotBeReadHoldsEverythingUntilItIsReadAgain() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = FlakyPersistence()
        makeStore(hub, persistence: persistence).setPrompt("saved")
        persistence.failLoads(true)
        let store = makeStore(hub, persistence: persistence)
        #expect(!store.storageLoaded)
        #expect(store.storageProblem == .cannotLoad)
        #expect(store.startBlockReason == .waiting)
        persistence.failLoads(false)
        let retry = Task { await store.retryStorage() }
        try await hub.answer("model/list", try modelList([]))
        await retry.value
        #expect(store.storageLoaded)
        #expect(store.storageProblem == nil)
        #expect(store.prompt == "saved")
        await hub.shutDown()
    }

    @Test func aDraftThatCannotBeSavedIsNeverStarted() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = FlakyPersistence()
        let store = makeStore(hub, persistence: persistence)
        await store.setCwd("/project", refresh: false)
        persistence.failSaves(true)
        store.setPrompt("go", typing: true)
        try await settled("the launch draft save failed") { store.storageProblem == .cannotSave }
        #expect(store.prompt == "go")
        #expect(await store.start() == .blocked)
        #expect(!store.unconfirmedCreation)
        persistence.failSaves(false)
        await store.retryStorage()
        #expect(store.storageProblem == nil)
        try await hub.settle()
        #expect(hub.sentCount("thread/start") == 0)
        await hub.shutDown()
    }

    @Test func changesNothingInAFormWhoseStartIsOnItsWay() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        let before = (store.source, store.cwd, store.prompt, store.attachments, store.reasoning, store.model, store.accessMode)
        await store.setCwd("/elsewhere")
        store.setPrompt("something else")
        store.setReasoning("high")
        store.selectModel(modelA)
        store.setAccessMode(.restricted)
        store.setAttachments([InputItem(type: "image", mediaType: "image/png", data: Data([1]))])
        await store.changeHost("paradise-park")
        await store.applySetup(LaunchSetup(host: "paradise-park", cwd: "/elsewhere", model: nil, effort: "high", accessMode: nil))
        store.discard()
        #expect(store.source == before.0)
        #expect(store.cwd == before.1)
        #expect(store.prompt == before.2)
        #expect(store.attachments == before.3)
        #expect(store.reasoning == before.4)
        #expect(store.model == before.5)
        #expect(store.accessMode == before.6)
        #expect(store.submitting)
        hub.reply(start, startedThread())
        _ = await starting.value
        await hub.shutDown()
    }

    // MARK: A start that lands

    @Test func aLandedStartClearsTheDraftAndEmptiesTheForm() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        let store = makeStore(hub, persistence: persistence)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("fix the flaky test", typing: true)
        let starting = Task { await store.start() }
        try await hub.answer("thread/start", startedThread())
        #expect(createdRef(await starting.value) == "local:t")
        #expect(store.cwd == "")
        #expect(store.prompt == "")
        let reopened = makeStore(hub, persistence: persistence)
        #expect(reopened.prompt == "")
        #expect(!reopened.unconfirmedCreation)
        await hub.shutDown()
    }

    @Test func keepsTheDraftHeldWhenTheDeviceWontClearItAfterTheStartLands() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = FlakyPersistence()
        let store = makeStore(hub, persistence: persistence)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("fix the flaky test")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        persistence.failRemoves(true)
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) == "local:t")
        // The session exists: the draft stays, and Start cannot send it again.
        #expect(store.prompt == "fix the flaky test")
        #expect(store.problem == .createdButDraftKept)
        #expect(store.startMayRepeat)
        #expect(await store.start() == .blocked)
        let reopened = makeStore(hub, persistence: persistence)
        #expect(reopened.prompt == "fix the flaky test")
        #expect(reopened.unconfirmedCreation)
        try await hub.settle()
        #expect(hub.sentCount("thread/start") == 1)
        await hub.shutDown()
    }

    @Test func keepsTheDraftHeldWhenSavingTheHostsFillInsFailedWhileTheStartWasOut() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = FlakyPersistence()
        let store = makeStore(hub, persistence: persistence)
        let loading = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await loading.value
        store.selectModel(modelA)
        store.setReasoning("high")
        store.setPrompt("go")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        // The host drops the effort, and the device won't save the change.
        persistence.failSaves(true)
        var lowOnly = modelA
        lowOnly.reasoningEffortLevels = ["low"]
        let refresh = Task { await store.loadModels(refresh: true) }
        try await hub.answer("model/list", try modelList([lowOnly]))
        await refresh.value
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) == "local:t")
        #expect(store.prompt == "go")
        #expect(store.problem == .createdButDraftKept)
        #expect(store.startMayRepeat)
        persistence.failSaves(false)
        let stored = makeStore(hub, persistence: persistence)
        #expect(stored.reasoning == "high")
        #expect(stored.unconfirmedCreation)
        await hub.shutDown()
    }

    @Test func clearsTheDraftItSentEvenWhenTheHostsModelsChangeItWhileTheStartIsOut() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        let store = makeStore(hub, persistence: persistence)
        let loading = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await loading.value
        store.selectModel(modelA)
        store.setReasoning("high")
        store.setPrompt("go")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        var lowOnly = modelA
        lowOnly.reasoningEffortLevels = ["low"]
        let refresh = Task { await store.loadModels(refresh: true) }
        try await hub.answer("model/list", try modelList([lowOnly]))
        await refresh.value
        #expect(store.reasoning == "")
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) == "local:t")
        #expect(store.prompt == "")
        #expect(!store.unconfirmedCreation)
        #expect(!store.startMayRepeat)
        #expect(makeStore(hub, persistence: persistence).prompt == "")
        await hub.shutDown()
    }

    // MARK: A start that may already exist

    @Test func sendsNothingWhileTheConnectionIsAway() async throws {
        let hub = try LaunchHub(auto: quietRun)
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        let store = makeStore(hub, persistence: persistence)
        let run = try await running(store, hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")

        // A start queued while away would go out on the next connection,
        // after that connection had already written it off.
        await hub.session.suspend()
        await eventually { !store.isReady }
        #expect(store.startBlockReason == .waiting)
        #expect(await store.start() == .blocked)
        #expect(!store.unconfirmedCreation)
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key)?.unconfirmed == false)
        await hub.session.resume()
        try await hub.answer("evener/projects/recent", projectList([]))
        try await hub.answer("model/list", try modelList([]))
        try await hub.settle()
        #expect(hub.sentCount("thread/start") == 0)
        #expect(!store.startMayRepeat)
        run.cancel()
        await hub.shutDown()
    }

    @Test func aNewConnectionLeavesAStartInFlightUncertainAndHoldsTheSameDraft() async throws {
        let hub = try LaunchHub(auto: quietRun)
        await hub.connect()
        let store = makeStore(hub)
        let run = try await running(store, hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        #expect(!store.startMayRepeat)

        let starting = Task { await store.start() }
        _ = try await hub.request("thread/start")
        try await hub.reconnect()
        #expect([LaunchOutcome.failed, .obsolete].contains(await starting.value))
        try await hub.answer("evener/projects/recent", projectList([]))
        try await hub.answer("model/list", try modelList([]))
        #expect(!store.submitting)
        #expect(store.unconfirmedCreation)
        #expect(store.problem == .uncertain(hubMessage: nil, retrySafe: false))
        #expect(store.startMayRepeat)
        store.setPrompt("go, and also fix the docs")
        #expect(!store.startMayRepeat)
        store.setPrompt("go")
        #expect(store.startMayRepeat)
        run.cancel()
        await hub.shutDown()
    }

    @Test func holdsBackARestoredDraftWhoseStartWasNeverConfirmed() async throws {
        let hub = try LaunchHub()
        let persistence = InMemoryPersistence()
        try persistence.save(SavedLaunchDraft(
            draft: LaunchDraft(source: LaunchHost.local, cwd: "/project", prompt: "go", attachments: [], model: nil, reasoning: "", accessMode: nil),
            unconfirmed: true,
            clientMutationId: nil
        ), forKey: "launch.draft.\(hub.session.hub.id.uuidString.lowercased())")
        let store = makeStore(hub, persistence: persistence)
        #expect(store.startMayRepeat)
        #expect(store.problem == .earlierUnconfirmed)
        store.discard()
        #expect(!store.startMayRepeat)
    }

    @Test func refusesToStartADraftWhoseStartMayExist() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        try persistence.save(SavedLaunchDraft(
            draft: LaunchDraft(source: LaunchHost.local, cwd: "/project", prompt: "go", attachments: [], model: nil, reasoning: "", accessMode: nil),
            unconfirmed: true,
            clientMutationId: nil
        ), forKey: "launch.draft.\(hub.session.hub.id.uuidString.lowercased())")
        let store = makeStore(hub, persistence: persistence)
        let loading = Task { await store.loadModels(refresh: true) }
        try await hub.answer("model/list", try modelList([]))
        await loading.value
        #expect(store.startMayRepeat)
        #expect(store.startBlockReason == .mayRepeat)
        #expect(await store.start() == .blocked)
        // Changed, it is a new draft, and starts.
        store.setPrompt("go, and fix the docs")
        let starting = Task { await store.start() }
        try await hub.answer("thread/start", startedThread())
        #expect(createdRef(await starting.value) == "local:t")
        await hub.shutDown()
    }

    @Test func anUncertainDraftStaysHeldWhenTheHostsModelsFillItIn() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        try persistence.save(SavedLaunchDraft(
            draft: LaunchDraft(
                source: LaunchHost.local, cwd: "/project", prompt: "go", attachments: [],
                model: LaunchModelChoice(provider: "p", model: "a"), reasoning: "high", accessMode: nil
            ),
            unconfirmed: true,
            clientMutationId: nil
        ), forKey: key)
        let store = makeStore(hub, persistence: persistence)
        #expect(store.startMayRepeat)
        let loading = Task { await store.loadModels(refresh: true) }
        try await hub.answer("model/list", try modelList([modelA]))
        await loading.value
        #expect(store.model == modelA)
        #expect(store.reasoning == "high")
        #expect(store.startMayRepeat)
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key)?.unconfirmed == true)
        // A real edit still makes it a new draft.
        store.setPrompt("go, and fix the docs")
        #expect(!store.startMayRepeat)
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key)?.unconfirmed == false)
        await hub.shutDown()
    }

    @Test func anUncertainStartStaysHeldAcrossAReopenUntilTheDraftChanges() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        let own = makeStore(hub, persistence: persistence)
        await own.setCwd("/project", refresh: false)
        own.setPrompt("go")
        let starting = Task { await own.start() }
        hub.fail(try await hub.request("thread/start"))
        _ = await starting.value

        let reopened = makeStore(hub, persistence: persistence)
        #expect(reopened.unconfirmedCreation)
        #expect(reopened.prompt == "go")
        #expect(reopened.startMayRepeat)

        own.setPrompt("go, and fix the docs")
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key)?.unconfirmed == false)
        #expect(!makeStore(hub, persistence: persistence).startMayRepeat)
        // Put back as sent, it says a start may exist again.
        own.setPrompt("go")
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key)?.unconfirmed == true)
        await hub.shutDown()
    }

    // MARK: Hub refusals

    @Test func isNotHeldWhenTheHubSaysItRefusedBeforeAnySessionExisted() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        let store = makeStore(hub, persistence: persistence)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        hub.fail(
            try await hub.request("thread/start"),
            code: -32602,
            message: "cwd is not a directory",
            data: #"{"evenerErrorInfo":"invalidParams","mutationOutcome":"notAccepted"}"#
        )
        #expect(await starting.value == .failed)
        #expect(!store.startMayRepeat)
        #expect(store.problem == .notStarted(hubMessage: "cwd is not a directory"))
        let saved = try #require(try persistence.load(SavedLaunchDraft.self, forKey: key))
        #expect(saved.draft.prompt == "go")
        #expect(!saved.unconfirmed)
        // Started again, it goes out.
        let again = Task { await store.start() }
        hub.fail(try await hub.request("thread/start"), data: #"{"mutationOutcome":"notAccepted"}"#)
        #expect(await again.value == .failed)
        await hub.shutDown()
    }

    @Test func aRefusedStartKeepsTheHarnessDiagnostic() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/project", refresh: false)
        try await loadAcpHarnesses(store, hub)
        await store.selectHarness("first")
        store.setPrompt("go")
        let expected = try JSONDecoder().decode(HarnessDiagnostic.self, from: Data(harnessDiagnosticJSON.utf8))
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).harness == "first")
        hub.fail(
            start,
            code: -32014,
            message: "harness refused",
            data: #"{"evenerErrorInfo":"hubLaunch","mutationOutcome":"notAccepted","diagnostic":\#(harnessDiagnosticJSON),"diagnosticText":"TEXT-MARKER"}"#
        )
        #expect(await starting.value == .failed)
        #expect(store.problem == .notStarted(hubMessage: "harness refused", diagnostic: expected, diagnosticText: "TEXT-MARKER"))
        await hub.shutDown()
    }

    @Test func anUncertainStartKeepsTheHarnessDiagnostic() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/project", refresh: false)
        try await loadAcpHarnesses(store, hub)
        await store.selectHarness("first")
        store.setPrompt("go")
        let expected = try JSONDecoder().decode(HarnessDiagnostic.self, from: Data(harnessDiagnosticJSON.utf8))
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).harness == "first")
        hub.fail(
            start,
            code: -32603,
            message: "harness uncertain",
            data: #"{"evenerErrorInfo":"mutationOutcomeUnknown","mutationOutcome":"unknown","retryDisposition":"blocked","diagnostic":\#(harnessDiagnosticJSON),"diagnosticText":"TEXT-MARKER"}"#
        )
        #expect(await starting.value == .failed)
        #expect(store.problem == .uncertain(
            hubMessage: "harness uncertain", retrySafe: false, diagnostic: expected, diagnosticText: "TEXT-MARKER"))
        await hub.shutDown()
    }

    @Test func aStartDiagnosticLeavesWithTheHarnessOrHostThatFailed() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = makeStore(hub)
        await store.setCwd("/project", refresh: false)
        let load = Task { try await store.loadHarnesses() }
        try await hub.answer("evener/harnesses/list", #"{"data":[{"id":"first","kind":"acp"},{"id":"second","kind":"acp"}]}"#)
        try await load.value
        await store.selectHarness("first")
        store.setPrompt("go")
        let failure = #"{"evenerErrorInfo":"hubLaunch","mutationOutcome":"notAccepted","diagnostic":\#(harnessDiagnosticJSON),"diagnosticText":"TEXT-MARKER"}"#
        let starting = Task { await store.start() }
        hub.fail(try await hub.request("thread/start"), code: -32014, message: "harness refused", data: failure)
        #expect(await starting.value == .failed)
        #expect(store.problem != .notStarted(hubMessage: "harness refused"))
        await store.selectHarness("second")
        #expect(store.problem == .notStarted(hubMessage: "harness refused"))

        let again = Task { await store.start() }
        hub.fail(try await hub.request("thread/start"), code: -32014, message: "harness refused", data: failure)
        #expect(await again.value == .failed)
        #expect(store.problem != .notStarted(hubMessage: "harness refused"))
        let moving = Task { await store.changeHost("paradise-park") }
        await eventually { store.source == "paradise-park" }
        #expect(store.problem == .notStarted(hubMessage: "harness refused"))
        try await hub.answer("evener/host/request", forwarded: "evener/path/validate", #"{"path":"/project","valid":true}"#)
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([modelA]))
        await moving.value
        await hub.shutDown()
    }

    /// Loads two ACP harnesses, `first` and `second`. Only an ACP harness's
    /// start carries a diagnostic, so a test that injects one chooses one.
    private func loadAcpHarnesses(_ store: LaunchStore, _ hub: LaunchHub) async throws {
        let load = Task { try await store.loadHarnesses() }
        try await hub.answer("evener/harnesses/list", #"{"data":[{"id":"first","kind":"acp"},{"id":"second","kind":"acp"}]}"#)
        try await load.value
    }

    /// Fails a start with a chosen ACP harness so the store holds the refused
    /// start's diagnostic.
    private func refuseAStart(_ store: LaunchStore, _ hub: LaunchHub, harness: String) async throws {
        await store.setCwd("/project", refresh: false)
        try await loadAcpHarnesses(store, hub)
        await store.selectHarness(harness)
        store.setPrompt("go")
        let failure = #"{"evenerErrorInfo":"hubLaunch","mutationOutcome":"notAccepted","diagnostic":\#(harnessDiagnosticJSON),"diagnosticText":"TEXT-MARKER"}"#
        let starting = Task { await store.start() }
        hub.fail(try await hub.request("thread/start"), code: -32014, message: "harness refused", data: failure)
        #expect(await starting.value == .failed)
        #expect(store.problem != .notStarted(hubMessage: "harness refused"))
    }

    @Test func aSetupThatLeavesAChosenHarnessDropsTheStartDiagnosticAndKeepsTheMessage() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = makeStore(hub)
        try await refuseAStart(store, hub, harness: "first")
        await store.applySetup(LaunchSetup(host: LaunchHost.local, cwd: "/project", model: nil, effort: "", accessMode: nil))
        #expect(store.problem == .notStarted(hubMessage: "harness refused"))
        await hub.shutDown()
    }

    @Test func aSetupOnAnotherHostDropsTheStartDiagnosticAndKeepsTheMessage() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = makeStore(hub)
        try await refuseAStart(store, hub, harness: "first")
        let applying = Task {
            await store.applySetup(LaunchSetup(host: "paradise-park", cwd: "/project", model: nil, effort: "", accessMode: nil))
        }
        await eventually { store.source == "paradise-park" }
        #expect(store.problem == .notStarted(hubMessage: "harness refused"))
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([modelA]))
        await applying.value
        await hub.shutDown()
    }

    @Test func choosingAProjectOnAnotherHostDropsTheStartDiagnosticAndKeepsTheMessage() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = makeStore(hub)
        try await refuseAStart(store, hub, harness: "first")
        let kept = store.problem
        #expect(store.selectProject("/other", on: LaunchHost.local))
        #expect(store.problem == kept)
        #expect(store.selectProject("/src/remote", on: "paradise-park"))
        #expect(store.problem == .notStarted(hubMessage: "harness refused"))
        await hub.shutDown()
    }

    @Test func aBlockedUncertainStartKeepsItsHarnessDiagnosticWhenTheSourcesRefresh() async throws {
        let hub = try LaunchHub(features: idempotentHub, auto: quietRun)
        await hub.connect()
        let store = makeStore(hub)
        let run = try await running(store, hub)
        let local = Source(id: "local", kind: "local", online: true, threadStartIdempotency: true)
        store.setSources([local])
        await store.setCwd("/project", refresh: false)
        try await loadAcpHarnesses(store, hub)
        let choosing = Task { await store.selectHarness("first") }
        try await hub.answer("model/list", try modelList([]))
        await choosing.value
        store.setPrompt("go")
        let expected = try JSONDecoder().decode(HarnessDiagnostic.self, from: Data(harnessDiagnosticJSON.utf8))
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).harness == "first")
        hub.fail(
            start,
            code: -32603,
            message: "harness uncertain",
            data: #"{"evenerErrorInfo":"mutationOutcomeUnknown","mutationOutcome":"unknown","retryDisposition":"blocked","diagnostic":\#(harnessDiagnosticJSON),"diagnosticText":"TEXT-MARKER"}"#
        )
        #expect(await starting.value == .failed)
        let kept = LaunchProblem.uncertain(
            hubMessage: "harness uncertain", retrySafe: false, diagnostic: expected, diagnosticText: "TEXT-MARKER")
        #expect(store.problem == kept)
        store.setSources([local, Source(id: "other", kind: "appwire", online: true, threadStartIdempotency: true)])
        #expect(store.problem == kept)
        run.cancel()
        await hub.shutDown()
    }

    @Test func aRetrySafeUncertainStartKeepsTheHubMessageWhenTheSourcesRefresh() async throws {
        let hub = try LaunchHub(features: idempotentHub, auto: quietRun)
        await hub.connect()
        let store = makeStore(hub)
        let run = try await running(store, hub)
        let local = Source(id: "local", kind: "local", online: true, threadStartIdempotency: true)
        store.setSources([local])
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        hub.fail(try await hub.request("thread/start"), message: "lost reply", data: #"{"mutationOutcome":"unknown"}"#)
        #expect(await starting.value == .failed)
        let kept = LaunchProblem.uncertain(hubMessage: "lost reply", retrySafe: true)
        #expect(store.problem == kept)
        store.setSources([local, Source(id: "other", kind: "appwire", online: true, threadStartIdempotency: true)])
        #expect(store.problem == kept)
        run.cancel()
        await hub.shutDown()
    }

    @Test func anUncertainRetryStopsPromisingASafeRetryWhenTheSourcesRemoveRetrySupport() async throws {
        let hub = try LaunchHub(features: idempotentHub, auto: quietRun)
        await hub.connect()
        let store = makeStore(hub)
        let run = try await running(store, hub)
        let local = Source(id: "local", kind: "local", online: true, threadStartIdempotency: true)
        store.setSources([local, Source(id: "remote", kind: "appwire", online: true, threadStartIdempotency: true)])
        let moving = Task { await store.changeHost("remote") }
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([]))
        await moving.value
        await store.setCwd("/remote", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        hub.fail(try await hub.request("thread/start"), message: "lost reply", data: #"{"mutationOutcome":"unknown"}"#)
        #expect(await starting.value == .failed)
        #expect(store.problem == .uncertain(hubMessage: "lost reply", retrySafe: true))
        store.setSources([local, Source(id: "remote", kind: "appwire", online: true, threadStartIdempotency: false)])
        #expect(store.problem == .uncertain(hubMessage: "lost reply", retrySafe: false))
        #expect(store.startMayRepeat)
        run.cancel()
        await hub.shutDown()
    }

    @Test(arguments: [-32602, -32000])
    func isHeldWhenTheHubFailedItWithoutSayingNoSessionExisted(code: Int) async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        let store = makeStore(hub, persistence: persistence)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        hub.fail(try await hub.request("thread/start"), code: code)
        #expect(await starting.value == .failed)
        #expect(store.startMayRepeat)
        #expect(store.problem != nil)
        let saved = try #require(try persistence.load(SavedLaunchDraft.self, forKey: key))
        #expect(saved.draft.prompt == "go")
        #expect(saved.unconfirmed)
        await hub.shutDown()
    }

    // MARK: Retiring

    @Test func aRetiredStoreLandsNothingSavesNothingAndStartsNothing() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        let store = makeStore(hub, persistence: persistence)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        // The hub is removed: its drafts go first, then its store retires.
        try persistence.remove(forKey: key)
        store.retire()
        #expect(store.retired)
        #expect(!store.submitting)
        hub.reply(start, startedThread())
        #expect(await starting.value == .obsolete)
        #expect(await store.start() == .blocked)
        store.setPrompt("anything")
        await store.retryStorage()
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key) == nil)
        await hub.shutDown()
    }

    // MARK: Idempotent starts

    @Test func savesTheKeyBeforeSendingAndRetriesWithTheSameKeyUntilTheStartLands() async throws {
        let hub = try LaunchHub(features: idempotentHub, auto: quietRun)
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        let store = makeStore(hub, persistence: persistence)
        let run = try await running(store, hub)
        #expect(store.supportsStartIdempotency)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("retry me")

        let first = Task { await store.start() }
        let firstStart = try await hub.request("thread/start")
        let initialID = try startParams(firstStart).clientMutationId
        #expect(!initialID.isEmpty)
        let saved = try #require(try persistence.load(SavedLaunchDraft.self, forKey: key))
        #expect(saved.unconfirmed)
        #expect(saved.clientMutationId == initialID)

        // The connection drops mid-flight. Whether the failure or the new
        // connection reaches the store first, the start is uncertain and safe
        // to retry.
        try await hub.reconnect()
        #expect([LaunchOutcome.failed, .obsolete].contains(await first.value))
        #expect(store.problem == .uncertain(hubMessage: nil, retrySafe: true))
        #expect(!store.startMayRepeat)
        try await hub.answer("evener/projects/recent", projectList([]))
        try await hub.answer("model/list", try modelList([]))
        run.cancel()

        // The app reopens from what it saved.
        let reopened = makeStore(hub, persistence: persistence)
        #expect(reopened.unconfirmedCreation)
        #expect(reopened.problem == .uncertain(hubMessage: nil, retrySafe: true))
        let reopenedRun = try await running(reopened, hub)
        #expect(reopened.supportsStartIdempotency)
        #expect(!reopened.startMayRepeat)

        let second = Task { await reopened.start() }
        let secondStart = try await hub.request("thread/start")
        #expect(try startParams(secondStart).clientMutationId == initialID)
        hub.fail(secondStart, message: "transient drop")
        #expect(await second.value == .failed)
        #expect(!reopened.startMayRepeat)
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key)?.clientMutationId == initialID)

        let third = Task { await reopened.start() }
        let thirdStart = try await hub.request("thread/start")
        #expect(try startParams(thirdStart).clientMutationId == initialID)
        hub.reply(thirdStart, startedThread("local:t-rec"))
        #expect(createdRef(await third.value) == "local:t-rec")
        #expect(reopened.problem == nil)
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key) == nil)
        reopenedRun.cancel()
        await hub.shutDown()
    }

    @Test func anyEditModelChangeHostSwitchRefusalOrBlockVoidsTheKey() async throws {
        let hub = try LaunchHub(features: idempotentHub, auto: quietRun)
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        let savedID = { try persistence.load(SavedLaunchDraft.self, forKey: key)?.clientMutationId }
        let store = makeStore(hub, persistence: persistence)
        let run = try await running(store, hub)
        store.setSources([
            Source(id: "local", kind: "local", online: true, threadStartIdempotency: true),
            Source(id: "cap-remote", kind: "appwire", online: true, threadStartIdempotency: true),
        ])

        let loading = Task { await store.setCwd("/project") }
        try await hub.answer("model/list", try modelList([modelA]))
        await loading.value
        store.selectModel(modelA)
        store.setReasoning("high")
        store.setPrompt("v1")
        var starting = Task { await store.start() }
        let start1 = try await hub.request("thread/start")
        let id1 = try startParams(start1).clientMutationId
        #expect(!id1.isEmpty)
        hub.fail(start1)
        _ = await starting.value

        // A refreshed list with the same model and effort keeps the key.
        var refresh = Task { await store.loadModels(refresh: true) }
        try await hub.answer("model/list", try modelList([modelA]))
        await refresh.value
        #expect(try savedID() == id1)

        // A list that drops the effort voids it, so a retry never reuses a
        // key for a different start.
        var lowOnly = modelA
        lowOnly.reasoningEffortLevels = ["low"]
        refresh = Task { await store.loadModels(refresh: true) }
        try await hub.answer("model/list", try modelList([lowOnly]))
        await refresh.value
        #expect(try savedID() == nil)
        #expect(store.startMayRepeat)

        // An edit makes it a new draft with a fresh key.
        store.setPrompt("v2")
        #expect(!store.startMayRepeat)
        starting = Task { await store.start() }
        let start2 = try await hub.request("thread/start")
        let id2 = try startParams(start2).clientMutationId
        #expect(!id2.isEmpty)
        #expect(id2 != id1)
        hub.fail(start2)
        _ = await starting.value

        // Switching host voids it; a capable remote host gets a fresh one.
        let moving = Task { await store.changeHost("cap-remote") }
        try await hub.answer("evener/host/request", forwarded: "evener/path/validate", #"{"path":"/project","valid":true}"#)
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([lowOnly]))
        await moving.value
        #expect(try savedID() == nil)
        starting = Task { await store.start() }
        let start3 = try await hub.request("thread/start")
        let id3 = try startParams(start3).clientMutationId
        #expect(!id3.isEmpty)
        #expect(id3 != id2)
        hub.fail(start3)
        _ = await starting.value

        // notAccepted voids the key and lets Start go again at once.
        starting = Task { await store.start() }
        let start4 = try await hub.request("thread/start")
        #expect(try startParams(start4).clientMutationId == id3)
        hub.fail(start4, code: -32602, message: "bad cwd", data: #"{"evenerErrorInfo":"invalidParams","mutationOutcome":"notAccepted"}"#)
        _ = await starting.value
        #expect(try savedID() == nil)
        #expect(!store.unconfirmedCreation)
        #expect(!store.startMayRepeat)

        // A blocked retry voids the key and holds Start until the draft changes.
        starting = Task { await store.start() }
        let start5 = try await hub.request("thread/start")
        let id4 = try startParams(start5).clientMutationId
        #expect(!id4.isEmpty)
        #expect(id4 != id3)
        hub.fail(start5, data: #"{"evenerErrorInfo":"mutationOutcomeUnknown","mutationOutcome":"unknown","retryDisposition":"blocked"}"#)
        _ = await starting.value
        #expect(try savedID() == nil)
        #expect(store.startMayRepeat)
        #expect(await store.start() == .blocked)

        store.setPrompt("v3")
        #expect(!store.startMayRepeat)
        starting = Task { await store.start() }
        let start6 = try await hub.request("thread/start")
        #expect(try startParams(start6).clientMutationId != id4)
        hub.reply(start6, startedThread("cap-remote:t"))
        #expect(createdRef(await starting.value) == "cap-remote:t")
        run.cancel()
        await hub.shutDown()
    }

    @Test func anUnreachableHostLeavesAnUnansweredStartInDoubt() async throws {
        let hub = try LaunchHub(features: idempotentHub, auto: quietRun)
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        let unreachable = #"{"evenerErrorInfo":"sessionUnavailable","mutationOutcome":"notAccepted","retryDisposition":"none"}"#
        let store = makeStore(hub, persistence: persistence)
        let run = try await running(store, hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("run it once")

        // No earlier press is in doubt: the refusal is final.
        var starting = Task { await store.start() }
        var start = try await hub.request("thread/start")
        let refused = try startParams(start).clientMutationId
        hub.fail(start, data: unreachable)
        #expect(await starting.value == .failed)
        #expect(!store.unconfirmedCreation)

        starting = Task { await store.start() }
        start = try await hub.request("thread/start")
        let inDoubt = try startParams(start).clientMutationId
        #expect(!inDoubt.isEmpty)
        #expect(inDoubt != refused)
        hub.fail(start)
        #expect(await starting.value == .failed)

        starting = Task { await store.start() }
        start = try await hub.request("thread/start")
        #expect(try startParams(start).clientMutationId == inDoubt)
        hub.fail(start, data: unreachable)
        #expect(await starting.value == .failed)
        #expect(store.unconfirmedCreation)
        #expect(!store.startMayRepeat)
        run.cancel()

        // The doubt outlives the app along with the key.
        let reopened = makeStore(hub, persistence: persistence)
        let rerun = try await running(reopened, hub)
        starting = Task { await reopened.start() }
        start = try await hub.request("thread/start")
        #expect(try startParams(start).clientMutationId == inDoubt)
        hub.fail(start, data: unreachable)
        #expect(await starting.value == .failed)
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key)?.clientMutationId == inDoubt)

        starting = Task { await reopened.start() }
        start = try await hub.request("thread/start")
        #expect(try startParams(start).clientMutationId == inDoubt)
        hub.reply(start, startedThread("local:t"))
        #expect(createdRef(await starting.value) == "local:t")
        rerun.cancel()
        await hub.shutDown()
    }

    @Test func anEditVoidsTheKeyEvenWhenTheDraftIsPutBackAsItWasSent() async throws {
        let hub = try LaunchHub(features: idempotentHub, auto: quietRun)
        await hub.connect()
        let persistence = InMemoryPersistence()
        let key = "launch.draft.\(hub.session.hub.id.uuidString.lowercased())"
        let store = makeStore(hub, persistence: persistence)
        let run = try await running(store, hub)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        hub.fail(try await hub.request("thread/start"))
        _ = await starting.value
        #expect(!store.startMayRepeat)
        #expect(try persistence.load(SavedLaunchDraft.self, forKey: key)?.clientMutationId != nil)

        store.setPrompt("go, and fix the docs")
        store.setPrompt("go")
        // The draft is the one that may have started, and its key is gone, so
        // Start holds it rather than send it again.
        #expect(store.startMayRepeat)
        let saved = try #require(try persistence.load(SavedLaunchDraft.self, forKey: key))
        #expect(saved.unconfirmed)
        #expect(saved.clientMutationId == nil)
        run.cancel()
        await hub.shutDown()
    }

    @Test func olderHubsAndUnsettledOrOlderRemoteHostsStartWithoutAKey() async throws {
        let hub = try LaunchHub(features: idempotentHub, auto: quietRun)
        await hub.connect()
        let store = makeStore(hub)
        let run = try await running(store, hub)
        // A remote host before the manifest has said anything stays keyless.
        let moving = Task { await store.changeHost("older-remote") }
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([]))
        await moving.value
        await store.setCwd("/remote", refresh: false)
        store.setPrompt("remote")
        #expect(!store.supportsStartIdempotency)
        var starting = Task { await store.start() }
        var start = try await hub.request("thread/start")
        #expect(start.handlerParams["clientMutationId"] == nil)
        hub.fail(start)
        #expect(await starting.value == .failed)
        #expect(store.startMayRepeat)

        // The manifest settles saying the host does not honor a key.
        store.setPrompt("remote-2")
        store.setSources([
            Source(id: "local", kind: "local", online: true, threadStartIdempotency: true),
            Source(id: "older-remote", kind: "appwire", online: true, threadStartIdempotency: false),
        ])
        #expect(!store.supportsStartIdempotency)
        starting = Task { await store.start() }
        start = try await hub.request("thread/start")
        #expect(start.handlerParams["clientMutationId"] == nil)
        hub.fail(start)
        #expect(await starting.value == .failed)
        #expect(store.startMayRepeat)
        run.cancel()
        await hub.shutDown()
    }

    @Test func aHubWithoutIdempotentStartsSendsNoKey() async throws {
        let hub = try LaunchHub(auto: quietRun)
        await hub.connect()
        let store = makeStore(hub)
        let run = try await running(store, hub)
        #expect(!store.supportsStartIdempotency)
        await store.setCwd("/project", refresh: false)
        store.setPrompt("go")
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        #expect(start.handlerParams["clientMutationId"] == nil)
        hub.reply(start, startedThread())
        _ = await starting.value
        run.cancel()
        await hub.shutDown()
    }

    // MARK: Following the hub

    @Test func readsTheModelListAgainWhenTheHubAnnouncesAuthChanges() async throws {
        let hub = try LaunchHub(auto: quietRun)
        await hub.connect()
        let store = makeStore(hub)
        let run = try await running(store, hub, models: [modelA])
        #expect(store.models == [modelA])
        try #require(hub.session.connectionState.isReady)
        try deliver(hub, #"{"method":"evener/auth/updated","params":{}}"#)
        try await hub.answer("model/list", try modelList([modelA, modelB]))
        await eventually { store.models == [modelA, modelB] }
        run.cancel()
        await hub.shutDown()
    }

    @Test func readsLaunchDefaultsAndTheBranchForTheChosenPlaceOnly() async throws {
        let hub = try LaunchHub(auto: ["evener/host/list": #"{"hosts":[]}"#])
        await hub.connect()
        let store = makeStore(hub)
        let run = try await running(store, hub)
        #expect(store.launchDefaults == nil)
        #expect(store.knownAccessMode == nil)

        await store.setCwd("/project", refresh: false)
        let resolve = try await hub.request("evener/launch/resolve")
        #expect(try resolve.params(as: LaunchConfigResolveParams.self) == LaunchConfigResolveParams(cwd: "/project"))
        hub.reply(resolve, #"{"effective":{"sandbox":"workspace-write","model":"p/a","reasoningEffort":"high"}}"#)
        let head = try await hub.request("evener/git/head")
        #expect(try head.params(as: GitHeadParams.self) == GitHeadParams(cwd: "/project"))
        hub.reply(head, #"{"head":"main"}"#)
        await eventually { store.launchDefaults != nil && store.branch != nil }
        #expect(store.launchDefaults?.sandbox == "workspace-write")
        #expect(store.launchDefaults?.model == "p/a")
        #expect(store.launchDefaults?.reasoningEffort == "high")
        #expect(store.knownAccessMode == .workspaceWrite)
        #expect(store.branch == "main")

        // Another project: the old place's answers no longer show, and a late
        // answer for it never does.
        await store.setCwd("/other", refresh: false)
        #expect(store.launchDefaults == nil)
        #expect(store.branch == nil)
        let otherResolve = try await hub.request("evener/launch/resolve")
        let otherHead = try await hub.request("evener/git/head")
        await store.setCwd("/third", refresh: false)
        hub.reply(otherResolve, #"{"effective":{"sandbox":"restricted"}}"#)
        hub.reply(otherHead, #"{"head":"other"}"#)
        hub.reply(try await hub.request("evener/launch/resolve"), #"{"effective":{}}"#)
        hub.reply(try await hub.request("evener/git/head"), #"{"head":""}"#)
        await eventually { store.launchDefaults != nil }
        #expect(store.launchDefaults?.sandbox == "")
        #expect(store.knownAccessMode == .off)
        #expect(store.branch == nil)

        // The hub's launch settings changed: the defaults are read again.
        try deliver(hub, #"{"method":"evener/launch/updated","params":{}}"#)
        hub.reply(try await hub.request("evener/launch/resolve"), #"{"effective":{"sandbox":"read-only"}}"#)
        await eventually { store.launchDefaults?.sandbox == "read-only" }
        run.cancel()
        await hub.shutDown()
    }

    // MARK: Folders

    @Test func browsesTheChosenHostsFoldersAndKeepsOnlyTheNewestListing() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let first = Task { await store.browseFolder("/home/jesse") }
        let firstRead = try await hub.request("evener/paths/complete")
        #expect(try firstRead.params(as: PathsCompleteParams.self)
            == PathsCompleteParams(prefix: "/home/jesse/", limit: 100, includeFiles: false))
        #expect(store.folderListing == FolderListing(dir: "/home/jesse"))
        let second = Task { await store.browseFolder("") }
        let secondRead = try await hub.request("evener/paths/complete")
        #expect(try secondRead.params(as: PathsCompleteParams.self).prefix == "")
        hub.reply(secondRead, #"{"data":["/home/jesse/git/","/home/jesse/docs"]}"#)
        await second.value
        hub.reply(firstRead, #"{"data":["/stale"]}"#)
        await first.value
        #expect(store.folderListing?.dir == "")
        #expect(store.folderListing?.folders == ["/home/jesse/git", "/home/jesse/docs"])
        #expect(store.folderListing?.parent == nil)

        let failing = Task { await store.browseFolder("/nope") }
        hub.fail(try await hub.request("evener/paths/complete"))
        await failing.value
        #expect(store.folderListing?.failed == true)
        #expect(store.folderListing?.folders == nil)
        await hub.shutDown()
    }

    @Test func makesAFolderOnTheChosenHostAndBrowsesIntoIt() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let moving = Task { await store.changeHost("paradise-park") }
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([]))
        await moving.value

        let home = Task { await store.browseFolder("") }
        try await hub.answer("evener/host/request", forwarded: "evener/paths/complete", #"{"data":[]}"#)
        await home.value
        let making = Task { try await store.createFolder(named: " scratch ") }
        let create = try await hub.request("evener/host/request", forwarded: "evener/dirs/create")
        #expect(create.host == "paradise-park")
        #expect(try create.params(as: DirsCreateParams.self) == DirsCreateParams(path: "~/scratch"))
        hub.reply(create, #"{"path":"/Users/jesse/scratch","created":true}"#)
        let listing = try await hub.request("evener/host/request", forwarded: "evener/paths/complete")
        #expect(try listing.params(as: PathsCompleteParams.self).prefix == "/Users/jesse/scratch/")
        hub.reply(listing, #"{"data":[]}"#)
        #expect(try await making.value == "/Users/jesse/scratch")
        #expect(store.folderListing?.dir == "/Users/jesse/scratch")

        let nested = Task { try await store.createFolder(named: "inner") }
        let nestedCreate = try await hub.request("evener/host/request", forwarded: "evener/dirs/create")
        #expect(try nestedCreate.params(as: DirsCreateParams.self).path == "/Users/jesse/scratch/inner")
        hub.fail(nestedCreate)
        await #expect(throws: WireCallError.self) { try await nested.value }
        #expect(store.folderListing?.dir == "/Users/jesse/scratch")
        await hub.shutDown()
    }

    @Test func neverShowsTheFoldersOfAHostTheFormLeft() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let shown = Task { await store.browseFolder("/home/jesse") }
        try await hub.answer("evener/paths/complete", #"{"data":["/home/jesse/git"]}"#)
        await shown.value
        let late = Task { await store.browseFolder("/home/jesse/git") }
        let lateRead = try await hub.request("evener/paths/complete")
        let making = Task { try await store.createFolder(named: "scratch") }
        let create = try await hub.request("evener/dirs/create")

        let moving = Task { await store.changeHost("paradise-park") }
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([]))
        try await hub.answer("evener/host/request", forwarded: "model/list", try modelList([]))
        await moving.value
        #expect(store.folderListing == nil)
        hub.reply(lateRead, #"{"data":["/home/jesse/git/evener"]}"#)
        await late.value
        #expect(store.folderListing == nil)
        // The folder was made on the host it was asked of; the browser does
        // not go looking for that path on the new one.
        hub.reply(create, #"{"path":"/home/jesse/git/scratch","created":true}"#)
        #expect(try await making.value == "/home/jesse/git/scratch")
        #expect(store.folderListing == nil)
        try await hub.settle()
        #expect(hub.sentCount("evener/host/request", forwarded: "evener/paths/complete") == 0)
        await hub.shutDown()
    }

    // MARK: Closing the sheet

    @Test func closingTheSheetMidReadIsNotAFailedRead() async throws {
        let hub = try LaunchHub(auto: quietRun)
        await hub.connect()
        let store = makeStore(hub)
        let run = Task { await store.run() }
        _ = try await hub.request("evener/projects/recent")
        _ = try await hub.request("model/list")
        run.cancel()
        await run.value
        #expect(!store.projectsFailed)
        #expect(!store.modelsFailed)
        #expect(!store.loadingModels)
        await hub.shutDown()
    }
}

/// Delivers a notification on the hub's newest socket.
@MainActor
func deliver(_ hub: LaunchHub, _ frame: String) throws {
    try #require(hub.newestSocket).deliver(frame)
}

extension ConnectionState {
    var isReady: Bool {
        if case .ready = self { return true }
        return false
    }
}

extension JSONValue {
    var objectKeys: [String] {
        if case .object(let members) = self { return Array(members.keys) }
        return []
    }
}
