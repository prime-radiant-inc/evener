import AppWire
import AppWireTypes
import Testing

@testable import EvenerCore

/// Which history method the reads of a session use when the hub changes its
/// version between two connections.
@MainActor
struct HistoryMethodsAfterHubUpdateTests {
    private static let versioned = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead.name
    private static let plain = WireMethod<ThreadReadParams, ThreadReadResponse>.threadRead.name

    @Test func aNewConnectionAsksForTheVersionedReadAgain() async {
        let hub = Hub(knowsVersionedReads: false)
        let registry = ThreadSubscriptionRegistry(wire: hub)
        registry.connectionReady(generation: 1)
        await read(registry)
        await read(registry)
        #expect(hub.asked == [Self.versioned, Self.plain, Self.plain])

        hub.asked = []
        hub.knowsVersionedReads = true
        registry.connectionReady(generation: 2)
        await read(registry)
        await read(registry)
        #expect(hub.asked == [Self.versioned, Self.versioned])
    }

    @Test func aRefusalFromBeforeTheConnectionChangedSaysNothingOfTheNewHub() async {
        let hub = Hub(knowsVersionedReads: false)
        let registry = ThreadSubscriptionRegistry(wire: hub)
        registry.connectionReady(generation: 1)
        hub.beforeAnswer = {
            hub.beforeAnswer = nil
            registry.connectionReady(generation: 2)
        }
        await read(registry)

        hub.asked = []
        hub.knowsVersionedReads = true
        await read(registry)
        #expect(hub.asked == [Self.versioned])
    }

    private func read(_ registry: ThreadSubscriptionRegistry) async {
        _ = try? await registry.history.read(ThreadReadParams(ref: "local:session")) { _ in }
    }
}

/// A hub that refuses the methods it does not know and answers no other.
@MainActor
private final class Hub: ThreadWire {
    struct NoAnswer: Error {}

    var knowsVersionedReads: Bool
    var asked: [String] = []
    var beforeAnswer: (() -> Void)?
    let isConnectionReady = true
    let offersHistoryOutlines = true

    init(knowsVersionedReads: Bool) {
        self.knowsVersionedReads = knowsVersionedReads
    }

    func request<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R {
        asked.append(method.name)
        beforeAnswer?()
        if method.name.hasPrefix("evener/"), !knowsVersionedReads {
            throw WireCallError(code: JSONRPCErrorCode.methodNotFound, message: "", data: nil)
        }
        throw NoAnswer()
    }

    func request<P, R>(
        _ method: WireMethod<P, R>,
        _ params: P,
        apply: @escaping @MainActor (R) -> Void
    ) async throws -> R {
        try await request(method, params)
    }
}
