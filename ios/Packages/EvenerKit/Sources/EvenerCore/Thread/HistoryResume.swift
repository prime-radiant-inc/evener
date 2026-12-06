import AppWireTypes

extension ConversationCheckpoint {
    /// A delta has no complete window of its own. It is meaningful only against
    /// the same session, serving generation and history line that produced our cut.
    func matches(_ answer: ThreadHistoryReadResponse) -> Bool {
        guard let held = snapshot, let current = answer.snapshot, !held.incarnation.isEmpty else { return false }
        return !omittedOlder && threadID == answer.thread.id && imageSessionID == imageSessionId(of: answer.thread)
            && instanceID == answer.thread.evener.instanceId && bootGeneration == answer.bootGeneration
            && epoch == answer.epoch && held.incarnation == current.incarnation && held.length <= current.length
            && (answer.changes != nil || held.length == current.length) && !answer.replacedHeldHistory
    }

    func itemsNeedingMerge(_ changes: [ThreadItem], held: [TurnModel]) -> [ThreadItem] {
        let oldest = earliestPosition(held)
        var versions: [ThreadItemPosition: ItemModel] = [:]
        let wanted = Set(changes.filter(\.bodyOmitted).compactMap(\.position))
        for turn in held {
            for item in turn.items {
                if let position = item.position, wanted.contains(position) { versions[position] = item }
            }
        }
        return changes.filter { item in
            guard let position = item.position else { return true }
            if let oldest, comparePositions(position, oldest) == .orderedAscending { return false }
            guard item.bodyOmitted, let cached = versions[position],
                itemIdentity(cached) == (item.transcriptKey.nonEmpty ?? item.id), let version = cached.version
            else { return true }
            return version < item.version || cached.ephemeralFlush == true
        }
    }
}
