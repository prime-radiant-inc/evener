/// Which lines of what a call read, changed or printed its opened row
/// shows. The rest are a tap away, on the call's full details.
public struct PreviewWindow: Equatable, Sendable {
    /// What the lines are, which decides how many are shown and from which
    /// end.
    public enum Content: Sendable {
        /// A file's lines or a diff: the first six.
        case code
        /// What a command printed: the last three, because its result is at
        /// its end.
        case commandOutput
        /// What any other tool returned: the first three.
        case result
        /// What a failed call said went wrong: all of it up to six lines,
        /// else the last three, where a failure says what stopped it.
        case error

        var limit: Int {
            switch self {
            case .code: 6
            case .commandOutput, .result, .error: 3
            }
        }
    }

    /// The lines shown.
    public let shown: Range<Int>
    /// How many lines are left out.
    public let hidden: Int

    public init(lines count: Int, of content: Content) {
        if content == .error, count <= Content.code.limit {
            hidden = 0
            shown = 0..<count
            return
        }
        let kept = min(count, content.limit)
        hidden = count - kept
        switch content {
        case .code, .result: shown = 0..<kept
        case .commandOutput, .error: shown = hidden..<count
        }
    }
}
