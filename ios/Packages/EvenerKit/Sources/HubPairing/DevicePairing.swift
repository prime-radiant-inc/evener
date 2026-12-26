import AppWireTypes
import Foundation

/// The hub's answer to one claim (POST /api/device-pairing).
public enum PairingReply: Sendable, Equatable {
    /// The claim is registered and waits for the operator.
    case pending
    /// The operator approved this key. The envelope is lowercase hex.
    case approved(envelope: String)
    /// The operator approved a different key for this invitation.
    case rejected
    /// The invitation is unknown, cancelled, expired, or the hub restarted.
    case expired
}

public enum PairingRequestError: Error, Equatable, Sendable {
    /// No usable reply: a network failure, a timeout, or a status the hub
    /// uses for a request it could not take (400, 408, 5xx). Worth retrying
    /// with the same key.
    case unreachable
    /// The reply was not a claim reply. Worth retrying.
    case invalidResponse
    /// Eight other devices already claimed this invitation (429).
    case invitationFull
    /// The hub reported a comparison code other than the one this device
    /// computed for its own key.
    case comparisonMismatch
}

/// Where polling an invitation stands.
public enum PairingStatus: Sendable, Equatable {
    /// The hub holds this device's claim; the person compares codes and
    /// approves on the computer.
    case waiting
    /// The last poll failed in a way that may pass; polling continues.
    case retrying(PairingRequestError)
    /// Approved and opened. Polling has stopped.
    case approved(HubCredential)
    /// Another device was approved for this invitation. Polling has stopped.
    case rejected
    /// The invitation is gone. Polling has stopped.
    case expired
    /// Polling has stopped and this invitation cannot pair this device.
    case failed(PairingFailure)
}

public enum PairingFailure: Error, Equatable, Sendable {
    case invitationFull
    case comparisonMismatch
    case envelope(PairingEnvelopeError)
}

/// How redeeming a single-use sign-in link ended.
public enum SignInLinkResult: Sendable, Equatable {
    case redeemed(HubCredential)
    case expired
    case unreachable
    case unrecognized
    case cancelled
}

/// Claims invitations at the hub over its unauthenticated bootstrap route.
public struct DevicePairing: Sendable {
    /// The hub reads at most 1024 request bytes; a device reads at most 4096
    /// reply bytes (docs/device-pairing.md).
    static let responseLimit = 4096
    static let pollInterval: Duration = .seconds(1)
    static let signInRetryBudget: Duration = .seconds(15)

    private let http: any HubHTTPClient
    private let clientLabel: String
    private let clock: any Clock<Duration>

    /// `clientLabel` is how the hub lists this device's claim to the
    /// operator: 1–48 printable ASCII characters.
    public init(http: any HubHTTPClient, clientLabel: String) {
        self.init(http: http, clientLabel: clientLabel, clock: ContinuousClock())
    }

    init(http: any HubHTTPClient, clientLabel: String, clock: any Clock<Duration>) {
        precondition(
            (1...48).contains(clientLabel.utf8.count) && clientLabel.utf8.allSatisfy { (0x20...0x7E).contains($0) },
            "a pairing client label is 1–48 printable ASCII characters")
        self.http = http
        self.clientLabel = clientLabel
        self.clock = clock
    }

    /// Sends one claim and reads the reply, as requestPairingClaim in
    /// appwire-client/typescript/pairing.ts does.
    public func claim(_ claim: PairingClaim) async throws(PairingRequestError) -> PairingReply {
        let request = HubHTTPRequest(
            method: .post,
            url: claim.invitation.origin.url(path: "/api/device-pairing"),
            headers: ["Content-Type": "application/json"],
            body: Self.body(for: claim, client: clientLabel))
        let response: HubHTTPResponse
        do {
            response = try await http.send(request, responseLimit: Self.responseLimit)
        } catch .responseTooLarge {
            throw .invalidResponse
        } catch {
            throw .unreachable
        }
        switch response.status {
        case 200: break
        case 429: throw .invitationFull
        default: throw .unreachable
        }
        return try Self.reply(from: response.body, for: claim)
    }

    private static func body(for claim: PairingClaim, client: String) -> Data {
        // The hub refuses unknown fields; the generated type writes only its own.
        let body = DevicePairingClaimParams(
            invitation: claim.invitation.secret.lowercaseHex, publicKey: claim.publicKey.lowercaseHex, client: client)
        // Sorted keys make every poll's body byte-identical.
        let encoder = JSONEncoder()
        encoder.outputFormatting = .sortedKeys
        // Three plain strings always encode.
        return try! encoder.encode(body)
    }

    private static func reply(from data: Data, for claim: PairingClaim) throws(PairingRequestError) -> PairingReply {
        guard let body = try? JSONDecoder().decode(DevicePairingClaimResponse.self, from: data) else {
            throw .invalidResponse
        }
        switch body.state {
        case "pending", "approved":
            // Never show or trust a code from the network: it must be the one
            // this device computed.
            guard body.comparison == claim.comparison.text else { throw .comparisonMismatch }
            if body.state == "pending" { return .pending }
            // Go omits an empty envelope, so empty and absent are one case.
            guard !body.envelope.isEmpty else { throw .invalidResponse }
            return .approved(envelope: body.envelope)
        case "rejected": return .rejected
        case "expired": return .expired
        default: throw .invalidResponse
        }
    }

    /// Exchanges a single-use sign-in link (`PUT /auth/code/<code>`) for a
    /// revocable bearer credential. Uses `PUT` so older hubs reject the
    /// request with 405 before spending the browser link. Retries transient
    /// failures within `signInRetryBudget` before reporting `.unreachable`.
    public func redeem(_ link: SignInLink) async -> SignInLinkResult {
        await SignInRedemption(pairing: self, link: link).run()
    }

    private struct SignInCodeExchangeResponse: Decodable {
        let token: String
    }

    private actor SignInRedemption {
        let pairing: DevicePairing
        let link: SignInLink

        init(pairing: DevicePairing, link: SignInLink) {
            self.pairing = pairing
            self.link = link
        }

        func run() async -> SignInLinkResult {
            let request = HubHTTPRequest(
                method: .put,
                url: link.exchangeURL,
                headers: ["Accept": "application/json", "User-Agent": pairing.clientLabel])
            var totalWaited: Duration = .zero
            while !Task.isCancelled {
                var response: HubHTTPResponse?
                var tooLarge = false
                let elapsed = await pairing.clock.measure {
                    do throws(HubHTTPError) {
                        response = try await pairing.http.send(request, responseLimit: DevicePairing.responseLimit)
                    } catch {
                        switch error {
                        case .responseTooLarge:
                            tooLarge = true
                        case .unreachable:
                            break
                        }
                    }
                }
                totalWaited += elapsed
                if Task.isCancelled { return .cancelled }
                if tooLarge { return .unrecognized }
                if let response {
                    switch response.status {
                    case 200:
                        guard let decoded = try? JSONDecoder().decode(SignInCodeExchangeResponse.self, from: response.body),
                              !decoded.token.isEmpty,
                              !decoded.token.unicodeScalars.contains(where: \.isPairingControl)
                        else { return .unrecognized }
                        return .redeemed(HubCredential(origin: link.origin, token: decoded.token))
                    case 401:
                        return .expired
                    case 408, 500...599:
                        break
                    default:
                        return .unrecognized
                    }
                }
                let remaining = DevicePairing.signInRetryBudget - totalWaited
                if remaining <= .zero { return .unreachable }
                let delay = min(max(DevicePairing.pollInterval - elapsed, .zero), remaining)
                if delay > .zero {
                    do {
                        try await pairing.clock.sleep(for: delay)
                    } catch {
                        return .cancelled
                    }
                    totalWaited += delay
                }
            }
            return .cancelled
        }
    }

    /// Polls the claim until the invitation is approved, rejected, expired or
    /// unusable, starting requests at least a second apart. Each status is
    /// produced when the listener asks for the next one, so polling stops as
    /// soon as the listener stops listening or its task is cancelled. Every
    /// poll uses the same key.
    public func statuses(for claim: PairingClaim) -> AsyncStream<PairingStatus> {
        let poll = Poll(pairing: self, claim: claim)
        return AsyncStream(unfolding: { await poll.next() })
    }

    private actor Poll {
        let pairing: DevicePairing
        let claim: PairingClaim
        /// How long to wait before the next request may start: the poll
        /// interval less the time the previous request took.
        var wait: Duration?
        var finished = false

        init(pairing: DevicePairing, claim: PairingClaim) {
            self.pairing = pairing
            self.claim = claim
        }

        func next() async -> PairingStatus? {
            if finished { return nil }
            if let wait {
                do {
                    try await pairing.clock.sleep(for: max(wait, .zero))
                } catch {
                    finished = true
                    return nil
                }
            }
            var outcome: Result<PairingReply, PairingRequestError> = .failure(.unreachable)
            let elapsed = await pairing.clock.measure {
                do throws(PairingRequestError) {
                    outcome = .success(try await pairing.claim(claim))
                } catch {
                    outcome = .failure(error)
                }
            }
            wait = DevicePairing.pollInterval - elapsed
            let reply: PairingReply
            switch outcome {
            case .success(let value):
                reply = value
            case .failure(let error):
                if Task.isCancelled {
                    finished = true
                    return nil
                }
                switch error {
                case .unreachable, .invalidResponse: return .retrying(error)
                case .invitationFull: return end(.failed(.invitationFull))
                case .comparisonMismatch: return end(.failed(.comparisonMismatch))
                }
            }
            switch reply {
            case .pending:
                return .waiting
            case .approved(let envelope):
                do {
                    return end(.approved(try claim.openEnvelope(envelope)))
                } catch {
                    return end(.failed(.envelope(error)))
                }
            case .rejected:
                return end(.rejected)
            case .expired:
                return end(.expired)
            }
        }

        private func end(_ status: PairingStatus) -> PairingStatus {
            finished = true
            return status
        }
    }
}
