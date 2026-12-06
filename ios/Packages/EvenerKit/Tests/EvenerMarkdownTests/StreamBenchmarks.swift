import Foundation
import Testing
@testable import EvenerMarkdown

/// Wall-clock measurements of a streaming update, printed for a person to
/// read. They assert nothing and are skipped unless
/// `EVENER_MARKDOWN_BENCHMARKS=1` is set, because a time depends on the
/// machine and its load. `StreamWorkTests` holds the same shapes to a
/// deterministic bound.
///
///     EVENER_MARKDOWN_BENCHMARKS=1 swift test --package-path ios/Packages/EvenerKit \
///         --filter StreamBenchmarks            # add `-c release` for release numbers
@Suite(.enabled(if: ProcessInfo.processInfo.environment["EVENER_MARKDOWN_BENCHMARKS"] == "1"), .serialized)
struct StreamBenchmarks {
    /// The median time of one update that appends `token` to `reply`, on a
    /// stream that has already seen `reply`.
    private func medianUpdate(after reply: String, appending token: String, runs: Int = 9) -> Duration {
        var warmed = MarkdownStream()
        _ = warmed.update(reply)
        let grown = reply + token
        let clock = ContinuousClock()
        let times = (0..<runs).map { _ in
            var stream = warmed
            return clock.measure { _ = stream.update(grown) }
        }
        return times.sorted()[runs / 2]
    }

    private func report(_ name: String, _ reply: String, appending token: String) {
        let update = medianUpdate(after: reply, appending: token)
        let clock = ContinuousClock()
        let whole = clock.measure { _ = MarkdownDocument.parse(reply + token, streaming: true) }
        print("BENCHMARK \(name): \(reply.utf8.count) bytes, one update \(update), whole parse \(whole)")
    }

    @Test func mixedReply() {
        report("mixed reply", StreamShapes.mixedReply, appending: " and more")
    }

    @Test func openCodeBlock() {
        report("open code block", StreamShapes.openCodeBlock, appending: "    let next = value + 1\n")
    }

    @Test func openCodeBlockMidLine() {
        report("open code block, mid line", StreamShapes.openCodeBlock + "    let next", appending: " = value")
    }

    @Test func longList() {
        report("long list", StreamShapes.longList, appending: " and more")
    }

    @Test func longTable() {
        report("long table", StreamShapes.longTable, appending: "| `drain_test.go` | **rew")
    }
}

/// Replies of about 200 KB, each one long block of a kind an agent really
/// writes: a whole file in a fence, a long list, a long table.
enum StreamShapes {
    static let size = 200_000

    static let mixedReply: String = {
        var text = ""
        while text.utf8.count < size { text += StreamingCorpus.reply + "\n" }
        return text
    }()

    static let openCodeBlock: String = {
        var text = "Here is the whole file:\n\n```swift\n"
        var line = 0
        while text.utf8.count < size {
            text += "    let value\(line) = compute(input[\(line)], scale: 2) // step \(line)\n"
            line += 1
        }
        return text
    }()

    static let longList: String = {
        var text = "Every file I touched:\n\n"
        var item = 0
        while text.utf8.count < size {
            text += "- `Sources/Module/File\(item).swift`: renamed **value\(item)** and fixed the *drain* race\n"
            item += 1
        }
        return text
    }()

    static let longTable: String = {
        var text = "| File | Change | Lines |\n|:-----|:------:|------:|\n"
        var row = 0
        while text.utf8.count < size {
            text += "| `File\(row).swift` | **rewrite** of the *drain* path | \(row) |\n"
            row += 1
        }
        return text
    }()
}
