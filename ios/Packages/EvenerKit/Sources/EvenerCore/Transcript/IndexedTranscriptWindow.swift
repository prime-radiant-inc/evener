import AppWireTypes
import Foundation

/// A contiguous reading window around a Board hit. It never changes the
/// live thread's cursor, applied snapshot, or recorded history.
struct IndexedTranscriptWindow {
    let id = UUID()
    let incarnation: String
    let boot: String
    let epoch: UInt
    var turns: [TurnModel]
    var olderCursor: String
    var tail: ThreadItem
    var tailTurnIsComplete: Bool

    init?(page: ThreadHistoryTurnsListResponse, boundary: Turn, imageSessionRoute: String?) {
        guard let incarnation = page.snapshot?.incarnation,
              let tail = boundary.items.first, let position = tail.position,
              page.data.lazy.flatMap(\.items).allSatisfy({ comparePositions($0.position, position) == .orderedAscending })
        else { return nil }
        self.incarnation = incarnation
        boot = page.bootGeneration
        epoch = page.epoch
        turns = mergeHistory([], splitWireTurns(page.data + [boundary], imageSessionRoute: imageSessionRoute))
        olderCursor = page.nextCursor
        self.tail = tail
        tailTurnIsComplete = !boundary.hasLaterItems
    }

    mutating func prepend(_ page: ThreadHistoryTurnsListResponse, imageSessionRoute: String?) {
        turns = mergeHistory(turns, splitWireTurns(page.data, imageSessionRoute: imageSessionRoute))
        olderCursor = page.nextCursor
    }

    /// A positioned page is adjacent only when it still contains our last
    /// item. Logical turn selections can omit interleaved items.
    mutating func append(_ page: [Turn], imageSessionRoute: String?) -> Bool {
        guard let last = page.last, let next = last.items.last,
              comparePositions(next.position, tail.position) == .orderedDescending else { return false }
        guard !page.contains(where: { turn in
            guard let elision = turn.elision else { return false }
            return elision.capWithheld > 0 || elision.elidedBeyondCursorLimit > 0
                || elision.truncatedBeyondCursorLimit > 0
                || elision.excludedByType.values.contains { $0 > 0 }
        }) else { return false }
        guard page.lazy.flatMap(\.items).contains(where: { $0.transcriptKey == tail.transcriptKey && $0.position == tail.position })
        else { return false }
        turns = mergeHistory(turns, splitWireTurns(page, imageSessionRoute: imageSessionRoute))
        tail = next
        tailTurnIsComplete = !last.hasLaterItems
        return true
    }
}
