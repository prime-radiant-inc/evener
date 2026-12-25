import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// The New session form open on another machine, whose hub's answers and
/// host list the test gives one at a time.
@MainActor
private struct FarForm {
    /// What the form asks of its machine.
    static let reads = [
        "model/list", "evener/projects/recent", "evener/harnesses/list", "evener/launch/resolve", "evener/git/head",
    ]
    static let refusal = #"{"evenerErrorInfo":"actionUnavailable"}"#
    static let draft = LaunchDraft(
        source: "far", cwd: "/srv/app", prompt: "go", attachments: [],
        model: LaunchModelChoice(provider: "p", model: "a"), reasoning: "high", accessMode: .readOnly,
        enabledPlugins: ["lint"])

    let hub: LaunchHub
    let store: LaunchStore
    let pollClock = ManualClock()

    init() async throws {
        hub = try LaunchHub()
        let persistence = InMemoryPersistence()
        try persistence.save(
            SavedLaunchDraft(draft: Self.draft, unconfirmed: false, clientMutationId: nil),
            forKey: LaunchStore.draftKey(hubID: hub.session.hub.id))
        store = LaunchStore(
            session: hub.session, persistence: persistence, encodeFirstMessage: testFirstMessage, clock: pollClock)
        await hub.connect()
    }

    /// Reads the harnesses, as the sheet does on each connection.
    func readHarnesses() {
        Task { try? await store.loadHarnesses() }
    }

    func list(attached: Bool) async throws {
        try await hub.answer("evener/host/list", #"{"hosts":[{"name":"far","attached":\#(attached)}]}"#)
        await pollClock.waitForSleeper()
    }

    func poll(attached: Bool) async throws {
        await pollClock.waitForSleeper()
        pollClock.advance(by: .seconds(2))
        try await list(attached: attached)
    }

    /// Gives every request out for `read` to `respond`. A form's first
    /// connection reads its place's facts twice.
    func each(_ read: String, _ respond: (LaunchHub.Request) -> Void) async throws {
        repeat {
            respond(try await hub.request("evener/host/request", forwarded: read))
        } while hub.pending.contains { $0.forwarded == read }
    }

    /// Refuses every read, as the hub does while it has no channel to the
    /// machine.
    func refuse() async throws {
        await eventually { Self.reads.allSatisfy { read in hub.pending.contains { $0.forwarded == read } } }
        try await hub.settle()
        for read in Self.reads {
            try await each(read) { hub.fail($0, code: -32014, data: Self.refusal) }
        }
        await eventually { !store.loadingModels }
        try await hub.settle()
    }

    func answer(models: [ModelDescriptor] = [modelA, modelB], project: String) async throws {
        let answers = [
            "model/list": try modelList(models),
            "evener/projects/recent": projectList([project]),
            "evener/harnesses/list": #"{"data":[{"id":"evener","kind":"evener","label":"\#(project)"}]}"#,
            "evener/launch/resolve": #"{"effective":{"model":"\#(project)"}}"#,
            "evener/git/head": #"{"head":"\#(project)"}"#,
        ]
        await eventually { answers.keys.allSatisfy { read in hub.pending.contains { $0.forwarded == read } } }
        try await hub.settle()
        for (read, answer) in answers { try await each(read) { hub.reply($0, answer) } }
        await eventually {
            store.models == models && store.projects == [project] && store.harnesses.first?.label == project
                && store.launchDefaults?.model == project && store.branch == project
        }
    }

    var asked: [Int] { Self.reads.map { hub.sentCount("evener/host/request", forwarded: $0) } }
}

/// The form's machine coming back while the form is open.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct LaunchHostReturnTests {
    enum Absence: CaseIterable {
        /// The hub restarts and has the machine again before it is asked for
        /// its hosts, so no host list ever shows the machine away.
        case hubRestart
        /// The machine goes and comes back on one connection.
        case detached
        /// The form opens before the hub has the machine.
        case openedEarly
    }

    @Test(arguments: Absence.allCases)
    func readsTheMachineAgainOnceItIsBack(_ absence: Absence) async throws {
        let form = try await FarForm()
        let store = form.store
        let run = Task { await store.run() }
        form.readHarnesses()
        switch absence {
        case .hubRestart:
            try await form.list(attached: true)
            try await form.answer(project: "/before")
            try await form.hub.reconnect()
            form.readHarnesses()
            try await form.refuse()
        case .detached:
            try await form.list(attached: true)
            try await form.answer(project: "/before")
            try await form.poll(attached: false)
        case .openedEarly:
            try await form.list(attached: false)
            try await form.refuse()
        }
        let away = form.asked
        try await form.poll(attached: true)
        try await form.answer(project: "/after")
        #expect(store.startBlockReason == nil)

        // The person's draft is as they left it.
        #expect(store.source == "far")
        #expect(store.cwd == "/srv/app")
        #expect(store.prompt == "go")
        #expect(store.model == modelA)
        #expect(store.reasoning == "high")
        #expect(store.accessMode == .readOnly)
        #expect(store.enabledPlugins == ["lint"])

        // A machine that stays is not asked again.
        try await form.poll(attached: true)
        try await form.poll(attached: true)
        try await form.hub.settle()
        #expect(form.asked == away.map { $0 + 1 })
        run.cancel()
        await form.hub.shutDown()
    }

    @Test func asksAMachineThatKeepsRefusingOnlyOnceMoreUntilItLeaves() async throws {
        let form = try await FarForm()
        let run = Task { await form.store.run() }
        form.readHarnesses()
        try await form.list(attached: true)
        try await form.refuse()
        let first = form.asked
        try await form.poll(attached: true)
        try await form.refuse()
        try await form.poll(attached: true)
        try await form.poll(attached: true)
        try await form.hub.settle()
        #expect(form.asked == first.map { $0 + 1 })

        try await form.poll(attached: false)
        try await form.poll(attached: true)
        try await form.answer(project: "/after")
        run.cancel()
        await form.hub.shutDown()
    }

    @Test func keepsAnEffortChosenWhileTheMachineIsReadAgain() async throws {
        let form = try await FarForm()
        let store = form.store
        let run = Task { await store.run() }
        form.readHarnesses()
        try await form.list(attached: true)
        try await form.answer(project: "/before")
        try await form.hub.reconnect()
        form.readHarnesses()
        try await form.refuse()
        try await form.poll(attached: true)
        await eventually { store.loadingModels }
        store.setReasoning("low")
        try await form.answer(project: "/after")
        #expect(store.model == modelA)
        #expect(store.reasoning == "low")
        run.cancel()
        await form.hub.shutDown()
    }

    @Test func aStartOnItsWayIsLeftAloneAndTheMachineReadAfterIt() async throws {
        let form = try await FarForm()
        let store = form.store
        let run = Task { await store.run() }
        form.readHarnesses()
        try await form.list(attached: true)
        try await form.answer(project: "/before")
        let starting = Task { await store.start() }
        let start = try await form.hub.request("thread/start")
        let asked = form.asked
        try await form.poll(attached: false)
        try await form.poll(attached: true)
        try await form.hub.settle()
        #expect(form.asked == asked)

        form.hub.fail(start)
        #expect(await starting.value == .failed)
        try await form.poll(attached: true)
        try await form.answer(project: "/after")
        #expect(store.startMayRepeat)
        run.cancel()
        await form.hub.shutDown()
    }
}
