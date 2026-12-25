import AppWireTypes
import Foundation
import HubPairing
import Observation

/// Operator side of pairing. A receiver can collect its envelope after this screen closes.
@MainActor @Observable
public final class ClientPairing {
    public private(set) var issued: DevicePairingInvitation?
    public private(set) var payload: PairingInvitation?
    public private(set) var status = DevicePairingStatus()
    /// The sign-in link in the direct QR code.
    public private(set) var directLink: String?
    /// The sign-in link to send to another device: a sign-in of its own, unless
    /// the hub offers only the one link.
    public private(set) var sharedLink: String?
    public private(set) var busy = false
    public private(set) var problem: String?
    public private(set) var selectedKey: String?
    private let session: HubSession
    private var revision = 0

    /// An unused link stops working after ten minutes. The one it replaces still
    /// works for the last minute, for someone already scanning.
    private static let linkRenewal: Duration = .seconds(9 * 60)

    public init(session: HubSession) { self.session = session }

    public func discover(origin: String) async -> HubOrigin? {
        let revision = self.revision
        do {
            let scanned = try await session.call(.evenerMobilePairing, MobilePairingParams(origin: origin)).authUrl
            let shared = try await session.call(.evenerMobilePairing, MobilePairingParams(origin: origin)).authUrl
            let credential = try HubCredential(pairingLink: scanned)
            guard revision == self.revision else { return nil }
            directLink = scanned
            sharedLink = shared
            return credential.origin
        } catch {
            guard self.revision == revision else { return nil }
            let link = await manifestSignInLink()
            guard self.revision == revision else { return nil }
            directLink = link
            sharedLink = link
            return link == nil ? nil : session.hub.origin
        }
    }

    /// Replaces the links on screen before they stop working, and when the hub
    /// comes back, because a restarted hub forgets the unused ones. Runs until
    /// its task is cancelled.
    public func keepLinksWorking(origin: String) async {
        let shown = session.generation
        let generations = session.generations()
        async let reconnects: Void = {
            for await generation in generations where generation != shown { await renewLinks(origin: origin) }
        }()
        while (try? await session.clock.sleep(for: Self.linkRenewal)) != nil { await renewLinks(origin: origin) }
        await reconnects
    }

    private func renewLinks(origin: String) async {
        if directLink != nil { _ = await discover(origin: origin) }
    }

    private func manifestSignInLink() async -> String? {
        struct Manifest: Decodable { let start_url: String }
        guard let response = try? await session.get(path: "/manifest.webmanifest", responseLimit: 64 * 1024),
              response.status == 200,
              let manifest = try? JSONDecoder().decode(Manifest.self, from: response.body),
              let url = URL(string: manifest.start_url, relativeTo: session.hub.origin.root)?.absoluteURL,
              session.isHubOrigin(url),
              var parts = URLComponents(url: url, resolvingAgainstBaseURL: false),
              parts.fragment == nil,
              parts.query == nil || parts.queryItems == [URLQueryItem(name: "next", value: "/")]
        else { return nil }
        // The manifest may include a redirect to the browser workspace. Phone pairing consumes the auth path.
        parts.query = nil
        guard let link = parts.string, (try? HubCredential(pairingLink: link)) != nil else { return nil }
        return link
    }

    public func create(origin: String, tailnet: Bool) async {
        guard !busy, issued == nil || status.state == "expired" || status.state == "approved" else { return }
        revision += 1
        let revision = self.revision
        busy = true
        problem = nil
        do {
            let invite = try await session.call(.evenerDevicePairingCreate, DevicePairingCreateParams(origin: origin, tailnet: tailnet))
            guard self.revision == revision else { await cancel(invite); return }
            guard let payload = try? PairingInvitation(identifier: invite.invitation, address: invite.origin, tailnet: invite.tailnet) else {
                await cancel(invite)
                throw IssuedInvitationError.invalidReply
            }
            issued = invite
            self.payload = payload
            status = DevicePairingStatus(state: "pending")
            selectedKey = nil
        } catch {
            guard self.revision == revision else { return }
            problem = "Couldn’t create an invitation. Check the hub address and connection."
        }
        if self.revision == revision { busy = false }
    }

    public var canRefresh: Bool { issued != nil && (status.state == "pending" || status.state == "approved") }

    public func refresh() async {
        guard let issued, !busy, canRefresh else { return }
        let revision = self.revision
        do {
            let reply = try await session.call(.evenerDevicePairingRead, DevicePairingParams(invitation: issued.invitation))
            guard self.revision == revision else { return }
            if status.state != "approved" || reply.state != "pending" { status = reply }
            problem = nil
        } catch {
            guard self.revision == revision else { return }
            problem = "Waiting to reconnect to the hub…"
        }
    }

    public func comparison(for claim: DevicePairingClaim) -> ComparisonCode? {
        guard let payload, let code = ComparisonCode(invitation: payload, publicKeyHex: claim.publicKey),
              code.text == claim.comparison else { return nil }
        return code
    }

    public func approve(_ claim: DevicePairingClaim) async {
        guard let issued, !busy, status.state == "pending", status.claims.contains(claim),
              selectedKey == nil || selectedKey == claim.publicKey, comparison(for: claim) != nil else { return }
        revision += 1
        let revision = self.revision
        selectedKey = claim.publicKey
        busy = true
        problem = nil
        do {
            let reply = try await session.call(.evenerDevicePairingApprove, DevicePairingApproveParams(invitation: issued.invitation, publicKey: claim.publicKey))
            guard self.revision == revision else { return }
            status = reply
        } catch {
            guard self.revision == revision else { return }
            problem = "Checking whether the hub approved this device…"
        }
        busy = false
    }

    /// Invalidate inflight reads immediately. Cancellation after a lost approval
    /// reply could destroy an envelope the receiving client still needs.
    public func close() {
        revision += 1
        if let issued, selectedKey == nil, status.state == "pending" {
            Task { await cancel(issued) }
        }
        issued = nil
        payload = nil
        status = DevicePairingStatus()
        problem = nil
        directLink = nil
        sharedLink = nil
        busy = false
        selectedKey = nil
    }

    private func cancel(_ invite: DevicePairingInvitation) async {
        _ = try? await session.call(.evenerDevicePairingCancel, DevicePairingParams(invitation: invite.invitation))
    }
}

private enum IssuedInvitationError: Error { case invalidReply }
