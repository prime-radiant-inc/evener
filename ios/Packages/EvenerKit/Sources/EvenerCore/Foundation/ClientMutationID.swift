import Foundation

/// The identifier a mutation carries as `clientMutationId` for its whole
/// life: minted once, when the mutation is first written down, and reused on
/// every resend so the hub's dedup can recognize it.
public enum ClientMutationID {
    /// A fresh identifier: a random UUID in lowercase.
    public static func make() -> String {
        UUID().uuidString.lowercased()
    }
}
