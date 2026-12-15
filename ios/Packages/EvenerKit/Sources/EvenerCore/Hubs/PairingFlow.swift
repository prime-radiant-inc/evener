import Foundation
import HubPairing
import Observation

/// Takes what the person scanned, pasted or typed to a saved hub.
///
/// A pairing link carries the hub's credential and is saved at once. An
/// invitation is claimed, shows this device's comparison code, and is saved
/// when the computer approves it. A bare address is asked whether it is a hub,
/// then takes a token.
///
/// Everything a view needs is in `step` as facts with their values. The flow
/// holds no words.
@MainActor
@Observable
public final class PairingFlow {
    public enum Step: Equatable, Sendable {
        /// Nothing is underway: waiting for a code, a link or an address.
        case start
        /// An address and token are being typed. The status is what is known
        /// about `address` as it now reads.
        case address(AddressStatus)
        /// A credential is in hand and the hub is being saved.
        case saving(HubOrigin)
        /// An invitation is claimed and awaits approval on the computer.
        case invitation(InvitationWait)
        /// The hub is saved and is the active one.
        case paired(SavedHub, alreadySaved: Bool)
        /// Pairing stopped. Any new input starts again.
        case failed(Failure)
    }

    public enum AddressStatus: Equatable, Sendable {
        /// Nothing has been asked about the address yet.
        case untested
        /// The text cannot be a hub's address.
        case notAnAddress(HubOriginError)
        /// The address is being asked whether it is a hub.
        case testing
        /// An Evener hub answered at this origin.
        case hub(HubOrigin, HubHealth)
        /// Nothing answered. The address keeps being asked.
        case unreachable
        /// Something answered that is not an Evener hub. The address keeps
        /// being asked.
        case notAHub
        /// The address is a public hub's plain-HTTP origin, which the app
        /// will not use. The address and token stay in the form.
        case insecure(HubOrigin)
        /// The address is a hub, but the token spans more than one line.
        case tokenRefused
    }

    public struct InvitationWait: Equatable, Sendable {
        public let origin: HubOrigin
        /// The hub is reached through Tailscale.
        public let tailnet: Bool
        /// This device's own code, to compare with the one the computer shows.
        public let code: ComparisonCode
        /// The hub has taken this device's claim, so the computer shows the
        /// code. False until the hub first answers.
        public fileprivate(set) var registered: Bool
        /// Why the last request to the hub failed. Requests continue.
        public fileprivate(set) var trouble: PairingRequestError?
    }

    public enum Failure: Equatable, Sendable {
        /// The scanned or pasted text is not an invitation, a pairing link or
        /// a hub's address.
        case unrecognized
        /// The invitation ran out, was cancelled, or its hub restarted.
        case expired(HubOrigin)
        /// The computer approved a different device for this invitation.
        case denied(HubOrigin)
        /// Eight other devices already claimed this invitation.
        case invitationFull(HubOrigin)
        /// The hub reported a comparison code other than this device's own.
        case codeMismatch(HubOrigin)
        /// The approved credential could not be opened or used.
        case envelope(HubOrigin, PairingEnvelopeError)
        /// The credential store refused to save the hub.
        case notSaved(HubOrigin, HubCredentialStoreError)
        /// The hub's address would send its credential over a public network
        /// without encryption.
        case insecure(HubOrigin)
    }

    /// The blocked hub an explicit re-pair replaces when the new credential
    /// names the same authority over HTTPS.
    public private(set) var repairTarget: SavedHub?

    public private(set) var step: Step = .start {
        // What was typed lives only while address entry is open, so a token
        // never outlasts the form it was typed into.
        didSet {
            if case .address = step { return }
            address = ""
            token = ""
        }
    }

    /// The address being typed. It lives here so a fold or a rotation keeps
    /// it. Once the address has been checked, changing it checks it again.
    public var address = "" {
        didSet {
            if address != oldValue { addressChanged() }
        }
    }

    /// The token being typed, which may stay empty for a hub without one.
    public var token = ""

    /// How long typing must rest before a changed address is checked.
    static let typingPause: Duration = .milliseconds(600)
    /// How long after a failed check the same address is asked again.
    static let retryInterval: Duration = .seconds(3)
    /// How the hub lists this device's claim to its operator.
    static let clientLabel = "Evener for iPhone"

    private let hubs: HubsStore
    private let pairing: DevicePairing
    private let probe: HubHealthProbe
    private let clock: any Clock<Duration>
    private let claim: @Sendable (PairingInvitation) -> PairingClaim
    /// The check, the polling or the save now underway. Cancelling it stops
    /// every request and every wait it would have made.
    @ObservationIgnored private(set) var work: Task<Void, Never>?

    /// A flow that reaches hubs through `http` and saves into `hubs`.
    public convenience init(hubs: HubsStore, http: any HubHTTPClient) {
        self.init(
            hubs: hubs,
            pairing: DevicePairing(http: http, clientLabel: Self.clientLabel),
            probe: HubHealthProbe(http: http))
    }

    /// `clock` times the pause after typing and the wait between checks.
    /// `claim` makes this device's claim on an invitation, with a fresh key
    /// unless a test supplies a known one.
    init(
        hubs: HubsStore,
        pairing: DevicePairing,
        probe: HubHealthProbe,
        clock: any Clock<Duration> = ContinuousClock(),
        claim: @escaping @Sendable (PairingInvitation) -> PairingClaim = { PairingClaim(invitation: $0) }
    ) {
        self.hubs = hubs
        self.pairing = pairing
        self.probe = probe
        self.clock = clock
        self.claim = claim
    }

    // MARK: Input

    /// Takes scanned or pasted text, replacing whatever was underway. Returns
    /// whether the text was an invitation, a pairing link or a hub's address.
    ///
    /// Such text may be anything, so it is taken as an address only when it
    /// is a whole HTTP or HTTPS origin: nothing else is ever sent anywhere.
    @discardableResult
    public func submit(_ text: String) -> Bool {
        stop()
        switch PairingCode(scanned: text) {
        case .credential(let credential):
            step = .saving(credential.origin)
            work = Task { [weak self] in await self?.save(credential) }
        case .invitation(let invitation):
            wait(for: invitation)
        case nil:
            let text = text.trimmingCharacters(in: .whitespacesAndNewlines)
            guard text.contains("://"), (try? HubOrigin(text)) != nil else {
                step = .failed(.unrecognized)
                return false
            }
            address = text
            check(thenConnect: false)
        }
        return true
    }

    /// Opens address entry with nothing typed, replacing whatever was underway.
    public func enterAddress() {
        if case .address = step { return }
        stop()
        step = .address(.untested)
    }

    /// Saves the hub at the typed address with the typed token, first asking
    /// the address whether it is a hub unless that is already known.
    public func connect() {
        guard case .address(let status) = step else { return }
        if case .hub(let origin, _) = status {
            stop()
            work = Task { [weak self] in await self?.connect(to: origin) }
        } else {
            check(thenConnect: true)
        }
    }

    /// Pairs a replacement credential for a blocked hub, keeping its
    /// identity and local work when the address is the same authority over
    /// HTTPS. The target applies to the next credential only.
    public func repair(_ hub: SavedHub) {
        stop()
        repairTarget = hub
        step = .start
    }

    /// Stops whatever is underway and returns to the start. A hub that was
    /// already being saved stays saved.
    public func cancel() {
        stop()
        repairTarget = nil
        step = .start
    }

    private func stop() {
        work?.cancel()
        work = nil
    }

    // MARK: Addresses

    private func addressChanged() {
        // Typing asks nothing of the network until the person has asked once.
        guard case .address(let status) = step, status != .untested else { return }
        if address.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            stop()
            step = .address(.untested)
        } else {
            check(thenConnect: false, after: Self.typingPause)
        }
    }

    /// Asks the typed address whether it is a hub, and keeps asking while it
    /// is not. `thenConnect` saves the hub if the first answer finds one; a
    /// hub found by a later answer is only reported, so nothing is saved
    /// behind the person's back.
    private func check(thenConnect: Bool, after pause: Duration? = nil) {
        stop()
        step = .address(.testing)
        // The task holds the flow only while it asks, never while it waits,
        // so a flow nobody keeps stops asking.
        work = Task { [weak self, clock] in
            if let pause, (try? await clock.sleep(for: pause)) == nil { return }
            guard let origins = self?.typedOrigins() else { return }
            var connecting = thenConnect
            while await self?.ask(origins, connecting: connecting) == true {
                connecting = false
                if (try? await clock.sleep(for: Self.retryInterval)) == nil { return }
            }
        }
    }

    /// The origins the typed address may mean, likeliest first: an address
    /// typed without a scheme is tried over HTTPS, then over HTTP. Text that
    /// cannot be an address is reported and yields nil.
    private func typedOrigins() -> [HubOrigin]? {
        let text = address.trimmingCharacters(in: .whitespacesAndNewlines)
        do throws(HubOriginError) {
            if text.isEmpty { throw .empty }
            if text.contains("://") {
                let origin = try HubOrigin(text)
                guard origin.permitsCleartext else {
                    step = .address(.insecure(origin))
                    return nil
                }
                return [origin]
            }
            let https = try HubOrigin("https://\(text)")
            let http = try HubOrigin("http://\(text)")
            // A public address is never tried over plain HTTP, so an
            // unanswered HTTPS probe cannot silently downgrade the credential.
            return http.permitsCleartext ? [https, http] : [https]
        } catch {
            step = .address(.notAnAddress(error))
            return nil
        }
    }

    /// Asks `origins` once whether one of them is a hub, and reports the
    /// answer. Returns whether to ask again.
    private func ask(_ origins: [HubOrigin], connecting: Bool) async -> Bool {
        let status = await status(of: origins)
        if Task.isCancelled { return false }
        if case .hub(let origin, _) = status, connecting {
            await connect(to: origin)
            return false
        }
        step = .address(status)
        if case .hub = status { return false }
        return true
    }

    /// The first of `origins` that answers as a hub. Failing that, whether
    /// anything answered at all.
    private func status(of origins: [HubOrigin]) async -> AddressStatus {
        var answered = false
        for origin in origins {
            do {
                return .hub(origin, try await probe.probe(origin))
            } catch .notAHub {
                answered = true
            } catch {}
        }
        return answered ? .notAHub : .unreachable
    }

    private func connect(to origin: HubOrigin) async {
        do {
            await save(try HubCredential(address: origin.serialized, token: token))
        } catch {
            step = .address(.tokenRefused)
        }
    }

    // MARK: Invitations

    private func wait(for invitation: PairingInvitation) {
        let origin = invitation.origin
        guard origin.permitsCleartext else {
            step = .failed(.insecure(origin))
            return
        }
        let claim = claim(invitation)
        let waiting = InvitationWait(
            origin: origin, tailnet: invitation.tailnet, code: claim.comparison, registered: false, trouble: nil)
        step = .invitation(waiting)
        // The task holds the flow only while it reports a status, never
        // between polls, so a flow nobody keeps stops polling.
        work = Task { [weak self, pairing] in
            var waiting = waiting
            for await status in pairing.statuses(for: claim) {
                guard let self, !Task.isCancelled else { return }
                switch status {
                case .waiting:
                    waiting.registered = true
                    waiting.trouble = nil
                    self.step = .invitation(waiting)
                case .retrying(let error):
                    waiting.trouble = error
                    self.step = .invitation(waiting)
                case .approved(let credential):
                    await self.save(credential)
                case .rejected:
                    self.step = .failed(.denied(origin))
                case .expired:
                    self.step = .failed(.expired(origin))
                case .failed(.invitationFull):
                    self.step = .failed(.invitationFull(origin))
                case .failed(.comparisonMismatch):
                    self.step = .failed(.codeMismatch(origin))
                case .failed(.envelope(let error)):
                    self.step = .failed(.envelope(origin, error))
                }
            }
        }
    }

    // MARK: Saving

    private func save(_ credential: HubCredential) async {
        guard credential.origin.permitsCleartext else {
            step = .failed(.insecure(credential.origin))
            return
        }
        step = .saving(credential.origin)
        do {
            if let target = repairTarget {
                repairTarget = nil
                if let hub = try await hubs.repair(target.id, with: credential) {
                    step = .paired(hub, alreadySaved: true)
                    return
                }
            }
            let added = try await hubs.add(credential)
            if Task.isCancelled { return }
            step = .paired(added.hub, alreadySaved: added.alreadySaved)
        } catch {
            if Task.isCancelled { return }
            step = .failed(.notSaved(credential.origin, error))
        }
    }
}
