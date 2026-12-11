import Foundation
import Synchronization

/// What the app decides about a fenced `mermaid` block before any drawing:
/// whether it is a diagram, whether it is whole enough to draw, which
/// pictures it has already drawn, and what to show when drawing fails.
public enum MermaidDiagram {
    /// How long a render may take before the block shows its source.
    public static let timeLimit: Duration = .seconds(6)

    public static func isDiagram(language: String?) -> Bool {
        language?.lowercased() == "mermaid"
    }

    /// Whether the block can be drawn now. A block that ends a reply still
    /// streaming may be missing its closing fence or the rest of its text,
    /// and a block with nothing in it has nothing to draw.
    public static func isReady(_ block: MarkdownCodeBlock, endsStreamingReply: Bool) -> Bool {
        isDiagram(language: block.language)
            && !endsStreamingReply
            && !block.code.allSatisfy(\.isWhitespace)
    }

    public enum Fallback: Sendable, Equatable {
        /// Mermaid rejected the source, or the page could not draw it.
        case failed
        /// Drawing took longer than the time limit.
        case timedOut
    }

    public enum Outcome<Picture: Sendable & Equatable>: Sendable, Equatable {
        case picture(Picture)
        /// The block shows its source as any code block does.
        case source(Fallback)
    }

    /// Runs `render`, and answers with its picture, or with the source if
    /// it throws or is still running at `timeout`. The answer does not wait
    /// for a render that ignores cancellation.
    public static func outcome<Picture: Sendable & Equatable>(
        timeout: Duration = timeLimit,
        render: @escaping @Sendable () async throws -> Picture
    ) async -> Outcome<Picture> {
        await withCheckedContinuation { (continuation: CheckedContinuation<Outcome<Picture>, Never>) in
            let pending = Mutex<CheckedContinuation<Outcome<Picture>, Never>?>(continuation)
            @Sendable func finish(_ outcome: Outcome<Picture>) -> Bool {
                guard let continuation = pending.withLock({ $0.take() }) else { return false }
                continuation.resume(returning: outcome)
                return true
            }
            let timer = Task {
                try? await Task.sleep(for: timeout)
                _ = finish(.source(.timedOut))
            }
            let work = Task {
                do {
                    let picture = try await render()
                    if finish(.picture(picture)) { timer.cancel() }
                } catch {
                    if finish(.source(.failed)) { timer.cancel() }
                }
            }
            Task {
                await timer.value
                work.cancel()
            }
        }
    }

    /// What one picture depends on: the source, the appearance, and the
    /// width of the column it is drawn to fit, in whole points.
    public struct CacheKey: Hashable, Sendable {
        public var source: String
        public var isDark: Bool
        public var width: Int

        public init(source: String, isDark: Bool, width: Double) {
            self.source = source
            self.isDark = isDark
            self.width = Int(width.rounded())
        }
    }

    /// The most recent outcomes, so a diagram that scrolls back on screen
    /// is not drawn again. A timeout is not kept: the next try may do better.
    public struct Cache<Picture: Sendable & Equatable>: Sendable {
        private let capacity: Int
        private var outcomes: [CacheKey: Outcome<Picture>] = [:]
        private var order: [CacheKey] = []

        public init(capacity: Int) {
            self.capacity = capacity
        }

        public func outcome(for key: CacheKey) -> Outcome<Picture>? {
            outcomes[key]
        }

        public mutating func store(_ outcome: Outcome<Picture>, for key: CacheKey) {
            if outcome == .source(.timedOut) { return }
            if outcomes.updateValue(outcome, forKey: key) == nil {
                order.append(key)
                if order.count > capacity { outcomes[order.removeFirst()] = nil }
            }
        }
    }
}
