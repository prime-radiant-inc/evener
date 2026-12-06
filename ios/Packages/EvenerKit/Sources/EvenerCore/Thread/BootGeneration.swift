// Ported from appwire-client/typescript/bootGeneration.ts, which mirrors
// appwire.CompareBootGeneration (appwire/boot_generation.go) exactly.

/// What a client does with a read or history update, given the boot
/// generation it holds for the thread.
public enum BootGenerationAction: Hashable, Sendable {
    /// The same token as held: apply normally.
    case apply
    /// A lower generation of the same counter, from a daemon boot the client
    /// already moved past.
    case ignore
    /// Any other token: the thread's whole history is replaced by a fresh
    /// latest-window read.
    case replace
}

public enum BootGeneration {
    /// The token the hub stamps on a read served from the transcript with no
    /// daemon running (appwire.DaemonlessBootGeneration).
    public static let daemonless = "daemonless"
    /// The token on a failed read that never established who serves the
    /// thread (appwire.UnknownOwnerBootGeneration). It names no owner.
    public static let unknownOwner = "unknown-owner"

    /// Compares tokens "<n>", "<n>@<root>" and "daemonless". Two tokens
    /// compare numerically only when both are counters of the same owner;
    /// anything else that differs replaces. Nil is the empty token an older
    /// peer omits.
    public static func compare(held: String?, incoming: String?) -> BootGenerationAction {
        let heldToken = held ?? ""
        let incomingToken = incoming ?? ""
        if heldToken == incomingToken { return .apply }
        guard let heldCounter = parse(heldToken), let incomingCounter = parse(incomingToken),
            heldCounter.owner == incomingCounter.owner
        else { return .replace }
        if incomingCounter.counter < heldCounter.counter { return .ignore }
        if incomingCounter.counter == heldCounter.counter { return .apply }
        return .replace
    }

    /// The generation a wire token lets a client adopt, or nil when it names
    /// none: an omitted token or `unknown-owner`.
    public static func adoptable(_ token: String?) -> String? {
        guard let token, !token.isEmpty, token != unknownOwner else { return nil }
        return token
    }

    /// The generation a successful read lets a client adopt. A success
    /// carrying `daemonless` is saved-history provenance, not proof the daemon
    /// exited, so it adopts nothing.
    public static func live(_ token: String?) -> String? {
        let adopted = adoptable(token)
        return adopted == daemonless ? nil : adopted
    }

    /// Whether adopting `adopted` retires a sample stamped `candidate`: only a
    /// lower counter of the same owner does.
    public static func retires(adopted: String?, candidate: String?) -> Bool {
        guard let adopted, let stamp = adoptable(candidate) else { return false }
        return compare(held: adopted, incoming: stamp) == .ignore
    }

    /// Reads a counter token as Go's strconv.ParseUint does: decimal digits
    /// only, within UInt64.
    private static func parse(_ token: String) -> (counter: UInt64, owner: Substring)? {
        let number: Substring
        let owner: Substring
        if let at = token.firstIndex(of: "@") {
            number = token[..<at]
            owner = token[token.index(after: at)...]
            if owner.isEmpty { return nil }
        } else {
            number = token[...]
            owner = ""
        }
        guard !number.isEmpty, number.unicodeScalars.allSatisfy({ ("0"..."9").contains($0) }),
            let counter = UInt64(number)
        else { return nil }
        return (counter, owner)
    }
}
