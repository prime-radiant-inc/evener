import AppWireTypes
import Foundation
@testable import EvenerCore

// Wire builders for the thread sync tests, mirroring the reference suite's
// reducer.history.test.ts helpers: a projected history item's identity,
// position and version all follow from the entry ordinal it came from.

enum Kit {
    static let ref = "ref_h"
    static let threadId = "thr_h"
    static let now = instant(5000)

    static let capabilities = ThreadCapabilities(
        send: true, steer: true, interrupt: true, compact: true, clear: true, forkFromTurn: true, shutdown: true,
        changeModel: true, changeVisionModel: true, queue: true, goal: true, sharedNotes: true, rename: true
    )

    /// A wire millisecond stamp as the reducer's clock reads it.
    static func instant(_ milliseconds: Int) -> Date {
        Date(timeIntervalSince1970: Double(milliseconds) / 1000)
    }

    static func itemKey(_ turnId: String, _ ordinal: UInt, _ part: UInt = 0) -> String {
        "apptranscript-item-v2:\(turnId):\(ordinal):\(part)"
    }

    static func item(
        _ turnId: String,
        _ ordinal: UInt,
        part: UInt = 0,
        _ configure: (inout ThreadItem) -> Void = { _ in }
    ) -> ThreadItem {
        let key = itemKey(turnId, ordinal, part)
        var item = ThreadItem(
            type: "agentMessage",
            id: key,
            transcriptKey: key,
            position: ThreadItemPosition(entry: ordinal + 1, item: part),
            turnId: turnId,
            text: "entry \(ordinal)",
            version: ordinal + 1
        )
        configure(&item)
        return item
    }

    static func turn(_ id: String, _ version: UInt, _ items: [ThreadItem] = [], status: String = "completed") -> Turn {
        Turn(id: id, items: items, itemsView: .full, status: status, version: version)
    }

    static func thread(_ turns: [Turn], activeTurnId: String? = nil) -> WireThread {
        WireThread(
            id: threadId,
            sessionId: "sess_h",
            modelProvider: "anthropic/claude-sonnet-4-5",
            createdAt: 1,
            updatedAt: 1,
            status: ThreadStatus(type: activeTurnId == nil ? "idle" : "active"),
            cwd: "/tmp/project",
            cliVersion: "1.0.0",
            source: "evener",
            turns: turns,
            evener: EvenerThread(ref: ref, activeTurnId: activeTurnId ?? "", capabilities: capabilities)
        )
    }

    static func read(
        _ turns: [Turn],
        bootGeneration: String = "1",
        epoch: UInt = 0,
        incarnation: String = "inc_a",
        length: Int = 100,
        requestGeneration: UInt = 1,
        overlay: [OverlayItem] = [],
        authoritative: Bool = false,
        changes: HistoryChanges? = nil,
        olderCursor: String = "",
        activeTurnId: String? = nil
    ) -> ThreadHistoryReadResponse {
        ThreadHistoryReadResponse(
            thread: thread(turns, activeTurnId: activeTurnId),
            olderCursor: olderCursor,
            requestGeneration: requestGeneration,
            bootGeneration: bootGeneration,
            epoch: epoch,
            snapshot: SnapshotIdentity(incarnation: incarnation, length: length),
            overlay: overlay,
            authoritative: authoritative,
            changes: changes
        )
    }

    static func page(
        _ turns: [Turn],
        bootGeneration: String = "1",
        epoch: UInt = 0,
        incarnation: String = "inc_a",
        length: Int = 100,
        authoritative: Bool = false,
        nextCursor: String = ""
    ) -> ThreadHistoryTurnsListResponse {
        ThreadHistoryTurnsListResponse(
            data: turns,
            nextCursor: nextCursor,
            bootGeneration: bootGeneration,
            epoch: epoch,
            snapshot: SnapshotIdentity(incarnation: incarnation, length: length),
            authoritative: authoritative
        )
    }

    static func updated(
        _ items: [ThreadItem],
        _ turns: [Turn] = [],
        bootGeneration: String = "1",
        epoch: UInt = 0,
        incarnation: String = "inc_a",
        length: Int = 200
    ) -> ThreadNotification {
        .historyUpdated(
            HistoryUpdatedParams(
                threadId: threadId,
                ref: ref,
                bootGeneration: bootGeneration,
                epoch: epoch,
                snapshot: SnapshotIdentity(incarnation: incarnation, length: length),
                turns: turns.map { turn in
                    var scalars = turn
                    scalars.items = []
                    return scalars
                },
                items: items
            ))
    }

    static func upserted(_ item: OverlayItem) -> ThreadNotification {
        .overlayUpserted(OverlayUpsertedParams(threadId: threadId, ref: ref, item: item))
    }

    static func delta(_ key: String, _ text: String, field: OverlayDeltaField = .text) -> ThreadNotification {
        .overlayDelta(OverlayDeltaParams(threadId: threadId, ref: ref, key: key, field: field, delta: text))
    }

    static func overlayEnd(_ roundId: String) -> ThreadNotification {
        .overlayEnd(OverlayEndParams(threadId: threadId, ref: ref, roundId: roundId))
    }

    static func resync(bootGeneration: String = "", epoch: UInt = 0) -> ThreadNotification {
        .resync(ThreadResyncParams(threadId: threadId, ref: ref, bootGeneration: bootGeneration, epoch: epoch))
    }

    static func status(
        _ type: String,
        activeTurnId: String = "",
        askPending: Bool? = nil,
        capabilities: ThreadCapabilities? = nil
    ) -> ThreadNotification {
        .statusChanged(
            ThreadStatusChangedParams(
                threadId: threadId, ref: ref, status: ThreadStatus(type: type), askPending: askPending,
                capabilities: capabilities, activeTurnId: activeTurnId))
    }

    static func streamOverlay(_ turnId: String, _ roundId: String, _ attempt: Int, _ text: String) -> OverlayItem {
        let streamId = "\(roundId)/\(attempt)"
        let key = "stream:\(streamId):agentMessage"
        return OverlayItem(
            key: key, kind: .stream, turnId: turnId, roundId: roundId, streamId: streamId,
            item: ThreadItem(
                type: "agentMessage", id: key, turnId: turnId, text: text, status: "inProgress", roundId: roundId))
    }

    static func toolOverlay(_ turnId: String, _ roundId: String, historyKey: String, output: String) -> OverlayItem {
        let key = "tool:\(historyKey)"
        return OverlayItem(
            key: key, kind: .tool, turnId: turnId, roundId: roundId, callId: "call_1", historyKey: historyKey,
            item: ThreadItem(
                type: "commandExecution", id: key, turnId: turnId, callId: "call_1", output: output,
                status: "inProgress", roundId: roundId))
    }

    static func noticeOverlay(_ n: UInt, anchorEntry: UInt, turnId: String) -> OverlayItem {
        let key = "notice:\(n)"
        return OverlayItem(
            key: key, kind: .notice, turnId: turnId,
            anchor: ThreadItemPosition(entry: anchorEntry, item: 1 << 30, sub: n),
            item: ThreadItem(type: "systemMessage", id: key, turnId: turnId, text: "notice \(n)", status: "completed"))
    }

    static func hydrate(_ response: ThreadHistoryReadResponse) -> ThreadSyncState {
        ThreadSyncState(hydrating: response, ref: ref, now: now)
    }

    static func hydrate(_ turns: [Turn], activeTurnId: String? = nil, overlay: [OverlayItem] = []) -> ThreadSyncState {
        hydrate(read(turns, overlay: overlay, activeTurnId: activeTurnId))
    }
}

/// What a reader sees: each displayed turn and the ids of its items.
struct Shown: Equatable, CustomStringConvertible {
    let turn: String
    let items: [String]

    init(_ turn: String, _ items: [String]) {
        self.turn = turn
        self.items = items
    }

    var description: String { "\(turn): \(items)" }
}

extension ThreadSyncState {
    var shown: [Shown] { model.turns.map { Shown($0.id, $0.items.map(\.id)) } }

    func text(of id: String) -> String? {
        model.turns.lazy.flatMap(\.items).first { $0.id == id }?.text
    }

    func applying(_ notification: ThreadNotification, now: Date = Kit.now) -> ThreadSyncState {
        var next = self
        next.apply(notification, now: now)
        return next
    }

    /// Issues the next latest-window read the way the store does.
    func issued() -> (ThreadSyncState, UInt) {
        var next = self
        let generation = next.issueLatestWindowRead()
        return (next, generation)
    }

    func reading(_ response: ThreadHistoryReadResponse) -> ThreadSyncState {
        var next = self
        next.applyReadResponse(response, now: Kit.now)
        return next
    }

    func paging(_ page: ThreadHistoryTurnsListResponse) -> ThreadSyncState {
        var next = self
        _ = next.mergeOlderItemPage(page)
        return next
    }
}
