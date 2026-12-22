import AppWireTypes
import EvenerMarkdown
import Foundation
import Testing
@testable import EvenerCore

@Suite struct SessionMarkdownLinkTests {
    // The same UUIDv7 and encoded job owner used by identifier/ and the web client.
    let owner = "02wMz5TxvEMoJEDTDGOTil"
    var job: String { "job_\(owner)_000000000123" }
    var agent: String { "dlg_\(owner)" }
    var watch: String { "watch_\(owner)" }

    @Test func parsesAuthoredAndBareTargets() {
        #expect(SessionEntityLink("JOB:\(job)") == .job(id: job, owner: owner))
        #expect(SessionEntityLink(job) == .job(id: job, owner: owner))
        #expect(SessionEntityLink("agent:\(agent)") == .agent(agent))
        #expect(SessionEntityLink(agent) == .agent(agent))
        #expect(SessionEntityLink(watch) == .watch(watch))
        #expect(SessionEntityLink("task:9") == .task(9))
        #expect(SessionEntityLink("session:remote:thread") == .session("remote:thread"))
        for invalid in ["watch:\(watch)", "task:001", "task:9007199254740992", "task:2%203", "task: 1",
                        "dlg_02wMz5Txu66lWtmzJELfzf", "watch_02wMz5TxvEMdJt4gCiJKwd", "dlg_7q0PCLq3Ou8YT1MG6NeBKt",
                        "session:local:foo..bar", "session:../child", "job:\(agent)", "reports/\(agent).md",
                        "agent:dlg_legacy123", "dlg_legacy123"] {
            #expect(SessionEntityLink(invalid) == nil)
        }
    }

    @Test func linksPlainIDsWithoutRewritingCodeOrAuthoredLabels() throws {
        let prose = MarkdownDocument.parse("Inspect \(watch), `\(agent)`, [\(job)](task:3) and x\(agent).")
        guard case .paragraph(let text) = prose.blocks.first?.content else { Issue.record(); return }
        let linked = SessionEntityLink.linkingBareIDs(in: text)
        #expect(linked.runs.compactMap { $0.link?.absoluteString } == [watch, "task:3"])
    }

    @Test func aLinkedIDReadsAsTheEntitysTitleOrAShortHandle() throws {
        let prose = MarkdownDocument.parse("Job \(job) is running, then \(agent), then \(watch).")
        guard case .paragraph(let text) = prose.blocks.first?.content else { Issue.record(); return }
        let linked = SessionEntityLink.linkingBareIDs(in: text, titles: [job: "Ticker for forty seconds"])
        let labels = linked.runs.filter { $0.link != nil }.map { String(linked[$0.range].characters) }
        #expect(labels.first == "Ticker for forty seconds")
        #expect(String(linked.characters).hasPrefix("Job Ticker for forty seconds is running, then agent "))
        let bold = MarkdownDocument.parse("**\(job) failed**")
        guard case .paragraph(let strong) = bold.blocks.first?.content else { Issue.record(); return }
        let kept = SessionEntityLink.linkingBareIDs(in: strong, titles: [job: "Ticker"])
        #expect(kept.runs.allSatisfy { $0.inlinePresentationIntent?.contains(.stronglyEmphasized) == true })
        #expect(linked.runs.compactMap { $0.link?.absoluteString } == [job, agent, watch])
        #expect(labels.dropFirst().allSatisfy { $0.count < 20 && !$0.contains(owner) })
        let untitled = SessionEntityLink.linkingBareIDs(in: text, titles: [job: job])
        let fallback = untitled.runs.first { $0.link?.absoluteString == job }.map { String(untitled[$0.range].characters) }
        #expect(fallback?.contains(owner) == false)
    }

    @Test func aLongTitleIsCutSoItsLinkStaysShort() {
        let title = String(repeating: "rerun the whole suite ", count: 12)
        let linked = SessionEntityLink.linkingBareIDs(in: AttributedString(job), titles: [job: title])
        let label = String(linked.characters)
        #expect(label.count < 80)
        #expect(title.hasPrefix(String(label.dropLast())))
        #expect(linked.runs.compactMap { $0.link?.absoluteString } == [job])
    }

    /// A CRLF is one character to Swift, and ends a line all the same.
    @Test func aTitleWithACRLFKeepsItsFirstLineOnly() {
        let linked = SessionEntityLink.linkingBareIDs(
            in: AttributedString(job), titles: [job: "Run the suite\r\nthen report back"])
        #expect(String(linked.characters) == "Run the suite")
    }

    /// Find marks part of an id with a ground before links are resolved.
    @Test func anIDMarkedInPartStillReadsAsItsLinkedLabel() throws {
        for part in [0..<4, 10..<16] {
            var text = AttributedString("Job \(job) is running")
            let id = try #require(text.range(of: job))
            let start = text.characters.index(id.lowerBound, offsetBy: part.lowerBound)
            let end = text.characters.index(id.lowerBound, offsetBy: part.upperBound)
            text[start..<end][SearchMatchAttribute.self] = true
            let linked = SessionEntityLink.linkingBareIDs(in: text, titles: [job: "Ticker"])
            #expect(linked.runs.compactMap { $0.link?.absoluteString } == [job])
            let label = linked.runs.filter { $0.link != nil }.map { String(linked[$0.range].characters) }.joined()
            #expect(label == "Ticker")
        }
    }

    @Test func aShortHandleKeepsFindsMarkOnTheLettersOfTheIDItShows() throws {
        // The id, what Find marked in it, and what stays marked in the label.
        for (id, found, stays) in [
            (watch, "DTDGOTil", "DTDGOTil"), (watch, "watch", "watch"),
            (job, "job", "job"), (job, "0123", "0123"),
            (agent, "dlg", ""), (agent, "DTDGOTil", "DTDGOTil"),
        ] {
            var text = AttributedString(id)
            text.inlinePresentationIntent = .stronglyEmphasized
            let range = try #require(text.range(of: found))
            text[range][SearchMatchAttribute.self] = true
            let linked = SessionEntityLink.linkingBareIDs(in: text)
            let marked = linked.runs.filter { $0[SearchMatchAttribute.self] == true }
                .map { String(linked[$0.range].characters) }.joined()
            #expect(marked == stays, "\(found) in \(id)")
            #expect(linked.runs.allSatisfy {
                $0.link?.absoluteString == id && $0.inlinePresentationIntent == .stronglyEmphasized
            })
        }
    }

    @Test func onlyAnIDWithoutAKnownTitleAsksForTheListsThatNameIt() throws {
        let prose = MarkdownDocument.parse("Job \(job) and \(agent).")
        guard case .paragraph(let text) = prose.blocks.first?.content else { Issue.record(); return }
        var asked = 0
        _ = SessionEntityLink.linkingBareIDs(in: text, titles: [job: "Ticker", agent: "Auditor"]) { asked += 1 }
        #expect(asked == 0)
        _ = SessionEntityLink.linkingBareIDs(in: text, titles: [job: "Ticker"]) { asked += 1 }
        #expect(asked == 1)
        _ = SessionEntityLink.linkingBareIDs(in: text, titles: [job: job, agent: ""]) { asked += 1 }
        #expect(asked == 3)
        let plain = MarkdownDocument.parse("Nothing to name here, only `\(agent)`.")
        guard case .paragraph(let quiet) = plain.blocks.first?.content else { Issue.record(); return }
        _ = SessionEntityLink.linkingBareIDs(in: quiet) { asked += 1 }
        #expect(asked == 3)
    }

    @Test @MainActor func theDemoReplyNamesItsJobByTitleAndOpensItsLog() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let owner = DemoWorld.replyLinksSessionID
        let id = "job_\(owner)_000000000123"
        harness.app.router.open("local:\(owner)")
        let scope = try #require(hub.conversation)
        let observation = scope.activity.observe(.jobs)
        defer { _ = observation }
        try await settled("the demo job loads") { scope.activity.jobs.rows.contains { $0.jobId == id } }
        let row = try #require(scope.activity.jobs.rows.first { $0.jobId == id })
        let reply = AttributedString("It runs as \(id).")
        let linked = SessionEntityLink.linkingBareIDs(in: reply, titles: [id: shellJobTitle(row)])
        #expect(String(linked.characters) == "It runs as \(shellJobTitle(row)).")
        #expect(linked.runs.compactMap { $0.link?.absoluteString } == [id])
        let link = try #require(SessionEntityLink(id))
        await harness.app.router.open(link, from: scope)
        #expect(harness.app.router.path.last == .jobLog(ownerRef: "local:\(owner)", jobId: id))
    }

    @Test @MainActor func destinationsKeepTheSourceAndRevealTheExactTask() async throws {
        let (harness, scopeHub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .working))
        let scope = try #require(scopeHub.conversation)
        let router = harness.app.router
        await router.open(.job(id: job, owner: owner), from: scope)
        #expect(router.path.last == .jobLog(ownerRef: "local:\(owner)", jobId: job))
        await router.open(.session("other:child"), from: scope)
        #expect(router.path.last == .session(ref: "other:child"))
        #expect(router.selectedSession == scope.ref)
        await router.open(.task(12), from: scope)
        #expect(router.inspectorPath.last == .task(ref: scope.ref, id: 12))
        router.inspectorPath.removeLast()
        #expect(router.inspectorPath.last == .overview(ref: scope.ref, section: .tasks, taskID: 12))
        router.dismissSheet()
        await router.open(.agent(agent), from: scope)
        #expect(router.inspectorPath.last == .overview(ref: scope.ref, section: .agents))
        #expect(router.unresolvedAgentID == agent)
        await router.open(.watch(watch), from: scope)
        #expect(router.inspectorPath.suffix(2) == [.overview(ref: scope.ref, section: .watches), .watch(ref: scope.ref, id: watch)])
        router.dismissSheet()
        let receipt = try #require(WatchToolResult(operation: "clear", state: [
            "watch_id": .string(watch), "source": "self", "watching": false,
        ]))
        router.openWatch(watch, receiverRef: scope.ref, recorded: receipt)
        #expect(router.inspectorPath.last == .watch(ref: scope.ref, id: watch, recorded: receipt))
        router.dismissSheet()
        // A watch's notification carries the job it watches, so its details
        // reach that job's log after the hub stops listing the watch.
        router.openWatch(watch, receiverRef: scope.ref, watchedJob: "job_7")
        #expect(router.inspectorPath.last == .watch(ref: scope.ref, id: watch, watchedJob: "job_7"))
        router.dismissSheet()
        // It carries the watch's note too, which the details show once the
        // hub no longer has it.
        router.openWatch(watch, receiverRef: scope.ref, watchedJob: "job_7", note: "Tell me if it fails")
        #expect(router.inspectorPath.last
            == .watch(ref: scope.ref, id: watch, watchedJob: "job_7", note: "Tell me if it fails"))
        router.dismissSheet()
        router.open(scope.ref)
        router.path = []
        await router.open(.session(scope.ref), from: scope)
        #expect(router.path.isEmpty)
        router.present(.overview(ref: scope.ref, section: .notes))
        await router.open(.session(scope.ref), from: scope)
        #expect(router.inspectorPath.last == .conversation(.session(ref: scope.ref)))
        router.dismissSheet()
        router.open("another:workspace")
        await router.open(.job(id: job, owner: owner), from: scope, fromBoard: true)
        #expect(router.selectedSession == scope.ref)
        #expect(router.path == [.jobLog(ownerRef: "local:\(owner)", jobId: job)])
    }

    @Test @MainActor func anExplicitTapCanFindASettledGrandchildOnALaterPage() async {
        let hub = activityHub()
        let store = SessionActivityStore(hub: hub, subscriptions: FakeSubscriptions(), ref: activityRef,
                                        scope: .subtree, clock: ManualClock())
        let parent = activityDelegate("parent", childRef: "remote:parent")
        let unrelated = activityDelegate(agent, childRef: "remote:sibling", ownerRef: "remote:another")
        let child = activityDelegate(agent, childRef: "remote:settled", ownerRef: parent.childRef)
        hub.on(.evenerThreadDelegatesList) { params in
            params.cursor.isEmpty ? delegatesPage([parent, unrelated], next: "older", scope: .subtree)
                : delegatesPage([child], scope: .subtree)
        }
        #expect(hub.count(.evenerThreadDelegatesList) == 0)
        #expect(await store.lookupChild(agent, sessionID: "session") == child.childRef)
        #expect(hub.sent(.evenerThreadDelegatesList).map(\.cursor) == ["", "older"])
        #expect(await store.lookupChild(agent, sessionID: "replacement") == nil)
        #expect(await store.lookupChild("missing", sessionID: "session") == nil)
        #expect(hub.count(.evenerThreadDelegatesList) == 2)
        store.dispose()
    }

    @Test @MainActor func missingAmbiguousOrForeignChildRefsStayInTheRoster() async {
        let hub = activityHub()
        let store = SessionActivityStore(hub: hub, subscriptions: FakeSubscriptions(), ref: activityRef,
                                        scope: .subtree, clock: ManualClock())
        hub.on(.evenerThreadDelegatesList) { _ in
            delegatesPage([activityDelegate("blank", childRef: ""), activityDelegate("foreign", childRef: "other:child"),
                           activityDelegate("ambiguous", childRef: "remote:a"), activityDelegate("ambiguous", childRef: "remote:b")],
                          scope: .subtree)
        }
        for id in ["blank", "foreign", "ambiguous"] { #expect(await store.lookupChild(id, sessionID: "session") == nil) }
        store.dispose()
    }

    @Test @MainActor func matchingADelegateOnTheFirstPageDoesNotHideAConflictingChildOnTheNext() async {
        let hub = activityHub()
        let store = SessionActivityStore(hub: hub, subscriptions: FakeSubscriptions(), ref: activityRef,
                                        scope: .subtree, clock: ManualClock())
        hub.on(.evenerThreadDelegatesList) { params in
            params.cursor.isEmpty
                ? delegatesPage([activityDelegate(agent, childRef: "remote:a")], next: "more", scope: .subtree)
                : delegatesPage([activityDelegate(agent, childRef: "remote:b")], scope: .subtree)
        }
        #expect(await store.lookupChild(agent, sessionID: "session") == nil)
        #expect(hub.sent(.evenerThreadDelegatesList).map(\.cursor) == ["", "more"])
        store.dispose()
    }
}
