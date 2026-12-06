import AppWireTypes
import Foundation

extension EvenerDelegateInfo {
    func ownedChildRef(of thread: ThreadModel) -> String? {
        let owner = logicalOwnerSessionId.nonBlank ?? (parentDelegateId.isEmpty ? ownerSessionId : nil)
        guard let owner = owner?.nonBlank, owner == thread.threadId || owner == thread.imageSessionId else { return nil }
        let child = childRef.nonBlank ?? transcriptRef
        guard isValidTranscriptRef(child), child != thread.ref,
              child.prefix(while: { $0 != ":" }) == thread.ref.prefix(while: { $0 != ":" }) else { return nil }
        return child
    }
}

extension ThreadModel {
    mutating func rememberDestination(of delegate: EvenerDelegateInfo) {
        if let id = delegate.delegateId.nonBlank, let child = delegate.ownedChildRef(of: self) {
            delegateRefs[id, default: []].insert(child)
        }
    }
}

// Ported from appwire-client/typescript/transcriptItems.ts
// (upsertStableDelegate, mergeStableDelegate) and stableDelegate.ts
// (joinDelegateState, activityAfter): the reducer's fold for
// evener/delegate/updated.

/// `delegates` with `incoming` merged into the row of the same delegate id,
/// or appended.
func upsertStableDelegate(_ delegates: [EvenerDelegateInfo], _ incoming: EvenerDelegateInfo) -> [EvenerDelegateInfo] {
    guard let index = delegates.firstIndex(where: { $0.delegateId == incoming.delegateId }) else {
        return delegates + [incoming]
    }
    var next = delegates
    next[index] = mergeStableDelegate(current: delegates[index], incoming: incoming)
    return next
}

/// Durable fields order by projection revision; the drain hold orders by
/// hold sequence. latestActivityAt is the later of the two either way.
private func mergeStableDelegate(current: EvenerDelegateInfo, incoming: EvenerDelegateInfo) -> EvenerDelegateInfo {
    let incomingWins = incoming.projectionRevision > current.projectionRevision
    var joined = incomingWins ? incoming : current
    let other = incomingWins ? current : incoming
    if activityAfter(other.latestActivityAt, joined.latestActivityAt) {
        joined.latestActivityAt = other.latestActivityAt
    }
    // Compare the two original snapshots, never the merged winner against
    // itself.
    let newer = incoming.holdSequence >= current.holdSequence ? incoming : current
    joined.drainHeldByJobs = newer.drainHeldByJobs
    joined.runningJobCount = newer.runningJobCount
    joined.oldestRunningJobStartedAt = newer.oldestRunningJobStartedAt
    joined.drainHeldBySubagents = newer.drainHeldBySubagents
    joined.runningSubagentCount = newer.runningSubagentCount
    joined.holdSequence = newer.holdSequence
    return joined
}
