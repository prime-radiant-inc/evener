import Observation

/// The Markdown of one reply, parsed away from the main actor and kept
/// current as the reply's source grows.
///
/// Give it each new source with `update`. A view reads `rows`: while a
/// reply streams, every row but the last is the same value from one update
/// to the next, so only the last one is laid out again.
///
/// One parse runs at a time. Sources that arrive while it runs replace one
/// another, and the newest is parsed next, so a reply that streams faster
/// than it parses never builds a queue.
@MainActor
@Observable
public final class MarkdownContent {
    /// The rows of the newest source that has been parsed.
    public private(set) var rows: [MarkdownRow] = []
    /// Whether the source `rows` came from was still arriving.
    public private(set) var isStreaming = false
    /// The newest source given to `update`, parsed yet or not. It stands
    /// in for the rows until the first parse lands.
    public private(set) var source = ""

    @ObservationIgnored private var newestIsStreaming = false
    @ObservationIgnored private var hasUnparsedSource = false
    @ObservationIgnored private var parsing: Task<Void, Never>?
    @ObservationIgnored private let parser = Parser()

    public init() {}

    /// Shows `source`. Pass `isStreaming: true` while the reply is still
    /// arriving, so its unfinished end is shown the way it will settle, and
    /// false once it has ended.
    ///
    /// - Returns: A task that finishes once `rows` shows this source or one
    ///   given after it. Await it to hold a reply back until it is ready to
    ///   show; otherwise ignore it.
    @discardableResult
    public func update(_ source: String, isStreaming: Bool) -> Task<Void, Never> {
        if source != self.source { self.source = source }
        newestIsStreaming = isStreaming
        hasUnparsedSource = true
        if let parsing { return parsing }

        let task = Task {
            while hasUnparsedSource {
                hasUnparsedSource = false
                let streaming = newestIsStreaming
                let rows = await parser.rows(of: self.source, isStreaming: streaming)
                if rows != self.rows { self.rows = rows }
                if streaming != self.isStreaming { self.isStreaming = streaming }
            }
            parsing = nil
        }
        parsing = task
        return task
    }

    /// Owns the stream, so its state is only ever touched by one parse at a time.
    private actor Parser {
        private var stream = MarkdownStream()

        func rows(of source: String, isStreaming: Bool) -> [MarkdownRow] {
            if isStreaming { return stream.update(source).rows }
            let rows = stream.finish(source).rows
            // A finished reply needs the stream's memory no longer.
            stream = MarkdownStream()
            return rows
        }
    }
}

/// The parsed Markdown of many replies, one `MarkdownContent` for each,
/// so a reply is parsed once however often its row is built.
///
/// A conversation keeps one cache, gives it each reply's source as it
/// arrives or changes, and hands its views the content for the reply they
/// show.
@MainActor
public final class MarkdownContentCache<Key: Hashable & Sendable> {
    private var contents: [Key: MarkdownContent] = [:]

    public init() {}

    /// The content for `key`, empty until its source has been given.
    public func content(for key: Key) -> MarkdownContent {
        if let content = contents[key] { return content }
        let content = MarkdownContent()
        contents[key] = content
        return content
    }

    /// Gives the reply for `key` its newest source. See `MarkdownContent.update`.
    @discardableResult
    public func update(_ key: Key, source: String, isStreaming: Bool) -> Task<Void, Never> {
        content(for: key).update(source, isStreaming: isStreaming)
    }

    /// Forgets every reply but those in `keys`.
    public func removeAll(except keys: Set<Key>) {
        contents = contents.filter { keys.contains($0.key) }
    }
}
