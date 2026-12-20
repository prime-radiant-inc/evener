import AppWireTypes

/// A launch's receipt split for its evidence page: the ids it returned, which
/// fold under one row, and the rest, which read as its result.
public struct LaunchReceiptFields: Equatable, Sendable {
    /// The keys a tool's record names its entities by. A record that also
    /// carries other fields folds these away from them.
    public static let recordIdentityKeys: Set<String> = [
        "id", "job_id", "delegate_id", "work_id", "session_id", "watch_id", "transcript_ref",
    ]
    /// A launch's receipt also names the child session it started.
    public static let identifierKeys = recordIdentityKeys.union(["child_session_id"])

    public let identifiers: [String: JSONValue]
    public let result: [String: JSONValue]

    /// `hidesStatus` drops the receipt's status when the agent's own state
    /// is shown instead.
    public init(receipt: [String: JSONValue], hidesStatus: Bool) {
        identifiers = receipt.filter { Self.identifierKeys.contains($0.key) }
        result = receipt.filter { key, _ in
            !Self.identifierKeys.contains(key) && !(key == "status" && hidesStatus)
        }
    }
}
