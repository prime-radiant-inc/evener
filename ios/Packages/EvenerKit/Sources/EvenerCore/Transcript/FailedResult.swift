import AppWireTypes

/// Where a failed call's structured result says what went wrong: the words of
/// an `error`, `stderr` or `message` field, at any depth. A short preview
/// takes these so a nested one is never among what it leaves out.
public enum FailedResult {
    /// The fields that say what went wrong, the surest first.
    private static let errorKeys = ["error", "stderr", "message"]

    /// The words of the surest error field inside `value`; nil when it holds
    /// none. A blank field, or one that is not text, has no words.
    public static func errorWords(in value: JSONValue) -> String? { found(in: value)?.words }

    /// Which of `items` take a preview's `limit` places, in their own order:
    /// those that hold an error take theirs first.
    public static func listed(_ items: [JSONValue], limit: Int) -> [Int] {
        let ranks = items.map { found(in: $0)?.rank ?? errorKeys.count }
        let claimed = items.indices.sorted { (ranks[$0], $0) < (ranks[$1], $1) }
        return claimed.prefix(limit).sorted()
    }

    /// `keys` of an object with those that say what went wrong ahead: its own
    /// error fields, then the fields that hold one, the surest first, then
    /// error fields with no words, then the rest.
    public static func orderedKeys(_ keys: [String], in fields: [String: JSONValue]) -> [String] {
        let own = errorKeys.filter(keys.contains)
        let others = keys.filter { !own.contains($0) }
        func rank(_ key: String) -> Int? { fields[key].flatMap(found)?.rank }
        func speaks(_ key: String) -> Bool { fields[key].flatMap(words) != nil || rank(key) != nil }
        return own.filter(speaks) + errorKeys.indices.flatMap { surest in others.filter { rank($0) == surest } }
            + own.filter { !speaks($0) } + others.filter { rank($0) == nil }
    }

    private static func words(_ value: JSONValue) -> String? { value.stringValue?.trimmed.nonEmpty }

    private static func found(in value: JSONValue) -> (rank: Int, words: String)? {
        let inside: [JSONValue]
        var best: (rank: Int, words: String)?
        switch value {
        case .object(let fields):
            for (rank, key) in errorKeys.enumerated() {
                if let text = fields[key].flatMap(words) {
                    best = (rank, text)
                    break
                }
            }
            inside = fields.keys.sorted().compactMap { fields[$0] }
        case .array(let items): inside = items
        default: return nil
        }
        for child in inside {
            if let next = found(in: child), next.rank < best?.rank ?? errorKeys.count { best = next }
        }
        return best
    }
}
