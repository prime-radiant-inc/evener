import AppWire
import AppWireTypes
import Foundation
import Observation
import Synchronization
import Testing
@testable import EvenerCore

/// Thread stores over a real HubSession and a scripted socket: what the hub
/// sent in one order must reach the store in that order, however the frames
/// are batched and whatever else the main actor is doing.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct ThreadOrderingTests {
    typealias K = Kit

    /// What a second listener has seen, so a test can tell when everything
    /// the hub sent after a read has been delivered.
    @MainActor
    @Observable
    final class Witness {
        /// The request generation the newest rename it heard followed.
        var renamedAfter: UInt = 0
    }

    /// A hub that answers every history read with a thread still listing the
    /// approval `esc_<n>` as pending, where n is the read's request
    /// generation, and then, in the same breath, pushes that approval's
    /// resolution and a rename. The answer was cut before both, so both
    /// supersede it.
    private func hubResolvingEachReadsApproval() -> ScriptedHub {
        ScriptedHub(autoReply: { sent in
            guard let frame = SentFrame(sent), let id = frame.id, let method = frame.method else { return [] }
            if method == WireMethod<InitializeParams, InitializeResponse>.initialize.name {
                return [#"{"id":\#(id),"result":\#(initializeAnswer())}"#]
            }
            guard method == WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead.name,
                let params = try? frame.params(as: ThreadReadParams.self)
            else { return [#"{"id":\#(id),"result":{}}"#] }
            let generation = params.requestGeneration
            var read = Kit.read([Kit.turn("t1", 1, [Kit.item("t1", 0)])], requestGeneration: generation)
            read.thread.name = "read \(generation)"
            read.thread.evener.pendingEscalations = [
                SandboxEscalationRequested(
                    threadId: Kit.threadId, ref: Kit.ref, escalationId: "esc_\(generation)", tool: "read_file")
            ]
            return [
                #"{"id":\#(id),"result":\#(wireJSON(read))}"#,
                notificationFrame(
                    .evenerSandboxEscalationResolved,
                    SandboxEscalationResolved(threadId: Kit.threadId, ref: Kit.ref, escalationId: "esc_\(generation)")),
                notificationFrame(
                    .evenerThreadNameChanged,
                    ThreadNameChangedParams(threadId: Kit.threadId, ref: Kit.ref, name: "renamed \(generation)")),
            ]
        })
    }

    private func session(_ hub: ScriptedHub) throws -> HubSession {
        try HubSession(
            hub: savedHub(), client: ClientInfo(name: "evener-ios", version: "0.1.0"), dial: hub.dialer,
            http: RecordingHTTPClient(), clock: ManualClock())
    }

    /// A second listener that notes each rename: once it has heard the
    /// rename that follows a read, everything the hub sent for that read has
    /// been delivered.
    private func witness(of session: HubSession) -> (Witness, Task<Void, Never>) {
        let witness = Witness()
        let task = Task {
            for await event in await session.notifications() {
                guard case .notification(let notification) = event,
                    let rename = try? notification.params(as: .evenerThreadNameChanged),
                    let generation = rename.name.split(separator: " ").last.flatMap({ UInt($0) })
                else { continue }
                witness.renamedAfter = generation
            }
        }
        return (witness, task)
    }

    /// Returns true once the client asks `socket` for a thread's history;
    /// false when the socket closes or the test is cancelled first.
    private func asksForHistory(on socket: ScriptedTransport) async -> Bool {
        let read = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead.name
        while let sent = await socket.nextSent() {
            if SentFrame(sent)?.method == read { return true }
        }
        return false
    }

    @Test func aReadNeverLandsOnTopOfFramesTheHubSentAfterIt() async throws {
        let hub = hubResolvingEachReadsApproval()
        let session = try session(hub)
        let stores = ThreadStores(session: session)
        let (witness, witnessing) = witness(of: session)
        await session.start()
        let handle = stores.open(K.ref)
        let store = handle.store
        let socket = try await hub.nextConnection()

        var misordered: [UInt] = []
        var applied: UInt = 0
        for round in 1...2000 {
            if round > 1 {
                // An epochless resync asks for exactly one latest-window read.
                socket.deliver(
                    notificationFrame(.evenerThreadResync, ThreadResyncParams(threadId: K.threadId, ref: K.ref)))
            }
            let before = applied
            // A newer read is applied, nothing more is on its way, and the
            // rename the hub sent after that very read has been delivered.
            await eventually("read \(round) and the frames after it", within: .seconds(10)) {
                guard let newest = store.model?.history?.appliedGeneration else { return false }
                return newest > before && !store.isReading && witness.renamedAfter == newest
            }
            guard let generation = store.model?.history?.appliedGeneration, generation > before,
                witness.renamedAfter == generation
            else { break }
            applied = generation
            // The approval the hub resolved after the answer stays resolved,
            // and the rename that followed the answer stands.
            if store.model?.pendingEscalations.isEmpty != true || store.model?.name != "renamed \(generation)" {
                misordered.append(generation)
            }
        }
        #expect(misordered.isEmpty, "\(misordered.count) of 2000 reads were applied over newer frames")

        witnessing.cancel()
        handle.release()
        stores.close()
        await session.close()
    }

    @Test func aStoreAlwaysRereadsOnTheConnectionThatAnnouncedItself() async throws {
        let hub = hubResolvingEachReadsApproval()
        let session = try session(hub)
        // Whoever starts the session and whoever opens the stores need not
        // run at the same priority, and the app's start runs wherever the
        // scene phase change lands. Nothing may depend on which is quicker.
        let stores = await Task(priority: .high) { ThreadStores(session: session) }.value
        Task(priority: .background) { await session.start() }
        let handle = stores.open(K.ref)
        let store = handle.store
        // The first connection; each round below takes the one it dials.
        _ = try await hub.nextConnection()
        await eventually("the first read") { store.model?.history != nil && !store.isReading }

        var stranded: [Int] = []
        for round in 1...500 {
            let applied = store.model?.history?.appliedGeneration ?? 0
            await session.suspend()
            await session.resume()
            // The new connection's announcement must find the session ready:
            // a store that hears it first is refused its read and then waits
            // for an announcement that has already gone by, so it never asks
            // the new connection for history. Whether it asks is the store's
            // doing; how soon is the host's, so the request itself, not a
            // window, decides a strand.
            guard await asksForHistory(on: try await hub.nextConnection()) else {
                stranded.append(round)
                break
            }
            await eventually("the read on connection \(round + 1)") {
                (store.model?.history?.appliedGeneration ?? 0) > applied
                    && store.model?.history?.invalidatedAtGeneration == nil && !store.isReading
            }
            if (store.model?.history?.appliedGeneration ?? 0) <= applied {
                stranded.append(round)
                break
            }
        }
        #expect(stranded.isEmpty)

        handle.release()
        stores.close()
        await session.close()
    }
}

/// `value` as the JSON text a hub would put in a frame.
func wireJSON(_ value: some Encodable) -> String {
    String(decoding: (try? JSONEncoder().encode(value)) ?? Data("null".utf8), as: UTF8.self)
}

/// One notification frame as the hub sends it.
func notificationFrame<P: Encodable>(_ notification: WireNotification<P>, _ params: P) -> String {
    #"{"method":\#(wireJSON(notification.name)),"params":\#(wireJSON(params))}"#
}
