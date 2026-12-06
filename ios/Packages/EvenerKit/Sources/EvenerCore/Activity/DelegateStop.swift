import AppWire
import AppWireTypes
import Foundation

/// How a direct stop of one delegate went.
public enum DelegateStopResult: Hashable, Sendable {
    /// The hub is stopping its run; the delegates collection shows when it ends.
    case stopping
    /// It was already finishing; the delegates were reread to show how.
    case notRunning
    /// The hub no longer knows the delegate; the delegates were reread.
    case notFound
    /// The coordinator's hub cannot stop a delegate directly. Ask the
    /// coordinator instead.
    case unsupported
    case failed(ActivityFailure)
}

extension SessionActivityStore {
    /// Stops one delegate's run, as mobile-native/src/subagents/SubagentPanel.tsx
    /// does: read the coordinator (this store's ref) as it is now, without
    /// subscribing, because a coordinator that restarted runs under a new
    /// thread; then `evener/delegate/stop` naming that thread. Anything the
    /// delegate started keeps running.
    public func stopDelegate(_ delegateId: String) async -> DelegateStopResult {
        let coordinator: ThreadReadResponse
        do {
            coordinator = try await hub.call(.threadRead, ThreadReadParams(ref: ref, includeTurns: false))
        } catch {
            return .failed(ActivityFailure(error))
        }
        guard coordinator.thread.evener.capabilities.stopSubagent else { return .unsupported }
        do {
            let response = try await hub.call(
                .evenerDelegateStop,
                DelegateStopParams(threadId: coordinator.thread.id, ref: ref, delegateId: delegateId)
            )
            if response.outcome == .stopping { return .stopping }
            await load(.delegates)
            return .notRunning
        } catch let error as WireCallError where error.hasInfo(.methodNotFound) {
            return .unsupported
        } catch let error as WireCallError where error.hasInfo(.resourceNotFound) {
            await load(.delegates)
            return .notFound
        } catch {
            return .failed(ActivityFailure(error))
        }
    }
}
