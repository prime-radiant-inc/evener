import AppWireTypes
import Foundation
import HubPairing

extension DemoWorld {
    func issueInvitation(_ params: DevicePairingCreateParams) throws -> DevicePairingInvitation {
        let identifier = (0..<24).map { _ in String(format: "%02x", UInt8.random(in: .min ... .max)) }.joined()
        let payload = try PairingInvitation(identifier: identifier, address: params.origin, tailnet: params.tailnet)
        let receiver = PairingClaim(invitation: payload)
        let claim = DevicePairingClaim(publicKey: receiver.publicKey.map { String(format: "%02x", $0) }.joined(),
                                       client: "Demo receiver", comparison: receiver.comparison.text)
        pairingRequests[identifier] = DevicePairingStatus(state: "pending", claims: [claim])
        return DevicePairingInvitation(invitation: identifier, origin: params.origin, tailnet: params.tailnet,
                                       expiresAt: nowMs + 600_000)
    }

    func approveReceiver(_ params: DevicePairingApproveParams) throws -> DevicePairingStatus {
        guard var status = pairingRequests[params.invitation],
              status.claims.contains(where: { $0.publicKey == params.publicKey }) else {
            throw DemoWireError.invalidParams("unknown receiver")
        }
        status.state = "approved"
        status.approvedKey = params.publicKey
        pairingRequests[params.invitation] = status
        return status
    }
}
