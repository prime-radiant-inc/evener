import Foundation
import HubPairing
import Synchronization

/// A hub's two unauthenticated routes, scripted. Health replies are scripted
/// per origin, and an origin with none does not answer. Claim replies are one
/// list. The last reply of a list repeats.
final class ScriptedPairingHub: HubHTTPClient {
    enum Reply: Sendable {
        /// 200 with this body.
        case ok(String)
        case status(Int)
        case unreachable
    }

    private struct State {
        var health: [String: [Reply]] = [:]
        var claims: [Reply] = []
        var signIns: [Reply] = []
        var sent: [HubHTTPRequest] = []
    }

    private static let healthPath = "/api/health"
    private static let claimPath = "/api/device-pairing"
    private static let signInPrefix = "/auth/code/"

    private let state = Mutex(State())

    func health(at origin: String, _ replies: Reply...) {
        state.withLock { $0.health[origin] = replies }
    }

    func claims(_ replies: Reply...) {
        state.withLock { $0.claims = replies }
    }

    func signInCodes(_ replies: Reply...) {
        state.withLock { $0.signIns = replies }
    }

    /// Every request, in the order it was sent.
    var sent: [HubHTTPRequest] { state.withLock { $0.sent } }

    /// The origins whose health was asked for, in order.
    var probed: [String] {
        sent.map(\.url.absoluteString).filter { $0.hasSuffix(Self.healthPath) }.map { String($0.dropLast(Self.healthPath.count)) }
    }

    /// The claims sent, in order.
    var claimsSent: [HubHTTPRequest] {
        sent.filter { $0.url.path == Self.claimPath }
    }

    /// The single-use sign-in exchanges sent, in order.
    var signInsSent: [HubHTTPRequest] {
        sent.filter { $0.url.path.hasPrefix(Self.signInPrefix) }
    }

    func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        let reply = state.withLock { state -> Reply in
            state.sent.append(request)
            let url = request.url.absoluteString
            if url.hasSuffix(Self.healthPath) {
                return Self.next(&state.health[String(url.dropLast(Self.healthPath.count)), default: []])
            }
            if request.url.path.hasPrefix(Self.signInPrefix) {
                return Self.next(&state.signIns)
            }
            return Self.next(&state.claims)
        }
        switch reply {
        case .ok(let body): return HubHTTPResponse(status: 200, body: Data(body.utf8))
        case .status(let status): return HubHTTPResponse(status: status, body: Data())
        case .unreachable: throw .unreachable
        }
    }

    private static func next(_ replies: inout [Reply]) -> Reply {
        guard let first = replies.first else { return .unreachable }
        if replies.count > 1 { replies.removeFirst() }
        return first
    }
}
