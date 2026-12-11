#if DEBUG
import EvenerMarkdown
import SwiftUI

/// A long transcript, for judging how scrolling holds up: 150 turns, each a
/// person's message and a reply of prose, lists, code, diffs, and tables,
/// in one lazy stack.
///
/// Launched with `-galleryMeasure YES`, it scrolls itself at the speed of
/// a firm flick for ten seconds and then reports how the frames went, over
/// the bottom of the page and on standard output.
struct GalleryTranscript: View {
    private static let turnCount = 150
    private static let pointsPerSecond = 1800.0

    @State private var cache = MarkdownContentCache<Int>()
    @State private var rows: [TranscriptRow] = []
    @State private var position = ScrollPosition(edge: .top)
    @State private var recorder = GalleryFrameRecorder()
    @State private var report: String?

    /// One row of the transcript: a person's message, or one row of a reply.
    /// The transcript is one flat list of these, each exactly one view, so
    /// the lazy stack knows how many rows it has without building any.
    private struct TranscriptRow: Identifiable {
        enum Content {
            case question(String)
            case reply(MarkdownRow)
        }

        struct ID: Hashable {
            var turn: Int
            var node: MarkdownNodeID?
        }

        var id: ID
        var content: Content
    }

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                ForEach(rows) { row in
                    VStack(alignment: .leading, spacing: 0) {
                        switch row.content {
                        case .question(let text):
                            PersonBubbleSample(text: text)
                                .padding(.vertical, 22)
                        case .reply(let reply):
                            MarkdownRowView(reply)
                                .equatable()
                        }
                    }
                }
            }
            .padding(.horizontal, Metrics.pageMargin)
            .padding(.vertical, 16)
        }
        .scrollPosition($position)
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .safeAreaInset(edge: .bottom) {
            GalleryMeasureReport(report: report)
        }
        .navigationTitle(Text(verbatim: "A long transcript"))
        .navigationSubtitle(Text(verbatim: "\(Self.turnCount * 2) messages"))
        .toolbarTitleDisplayMode(.inline)
        .task {
            // Parsed as a conversation's store would: when the replies
            // arrive, before their rows are asked for.
            let parses = (0..<Self.turnCount).map { turn in
                cache.update(turn, source: TranscriptSamples.reply(turn), isStreaming: false)
            }
            for parse in parses { await parse.value }
            rows = (0..<Self.turnCount).flatMap { turn in
                [TranscriptRow(id: .init(turn: turn), content: .question(TranscriptSamples.question(turn)))]
                    + cache.content(for: turn).rows.map { TranscriptRow(id: .init(turn: turn, node: $0.id), content: .reply($0)) }
            }
            guard GalleryFrameRecorder.isRequested else { return }
            try? await Task.sleep(for: .seconds(1))
            let report = await recorder.record { elapsed in
                position.scrollTo(y: elapsed * Self.pointsPerSecond)
            } during: {
                try? await Task.sleep(for: .seconds(10))
            }
            self.report = report
            print("GALLERY TRANSCRIPT SCROLL: \(report)")
        }
    }
}

/// Invented turns. Each reply is put together from the kinds of block an
/// agent writes, chosen by the turn's number so every run is the same.
private enum TranscriptSamples {
    static func question(_ turn: Int) -> String {
        let questions = [
            "Why does the drain test fail one run in forty?",
            "Port the reducer and run it against the recorded fixtures.",
            "What changed in the composer since yesterday?",
            "Can the Board show which host a session runs on?",
            "Tighten the pairing errors, they read like stack traces.",
        ]
        return questions[turn % questions.count]
    }

    /// With `-galleryTranscriptOnly list|code|diff|table|quote|tasks|prose`,
    /// every reply holds that one kind of block between its paragraphs, for
    /// telling which kind costs what to scroll past.
    private static let only = UserDefaults.standard.string(forKey: "galleryTranscriptOnly")

    private static func includes(_ kind: String, _ isDue: Bool) -> Bool {
        only.map { $0 == kind } ?? isDue
    }

    static func reply(_ turn: Int) -> String {
        var parts = [
            "I looked at turn \(turn + 1). The short answer is that the **barrier** was missing, so `Drain` could return while a cleanup was still running. The hook runs on its own goroutine, which is why it only showed up *sometimes*.",
        ]
        if includes("list", turn % 2 == 0) {
            parts.append("""
            ## What I changed

            1. Added a barrier in `drain.go`, so cleanup waits.
            2. Rewrote the test on the scripted provider:
               - no network
               - no sleeps
            3. Removed the retry loop.
            """)
        }
        if includes("code", turn % 3 == 0) {
            parts.append("""
            ```swift
            mutating func apply(_ delta: ItemDelta) {
                guard turn.isOpen else { return }
                guard let index = items.firstIndex(where: { $0.id == delta.itemID }) else { return }
                items[index].text += delta.text
            }
            ```
            """)
        }
        if includes("diff", turn % 4 == 1) {
            parts.append("""
            ```diff
            @@ -10,3 +10,4 @@ func drain()
             start()
            -go cleanup()
            +wg.Add(1)
            +go func() { defer wg.Done(); cleanup() }()
             finish()
            ```
            """)
        }
        if includes("table", turn % 5 == 2) {
            parts.append("""
            | File | Change | Lines |
            |:-----|:------:|------:|
            | `drain.go` | barrier | 12 |
            | `drain_test.go` | **rewrite** | 80 |
            | `runner.go` | none | 0 |
            """)
        }
        if includes("quote", turn % 6 == 3) {
            parts.append("> The drain must not return while a cleanup is in flight.")
        }
        parts.append("The web client drops a partial reply on purpose. On a phone I think keeping it is right, because the person may have read half of it before the connection dropped. Run `make test` and it should pass every time.")
        if includes("tasks", turn % 7 == 4) {
            parts.append("- [x] Reproduce locally\n- [x] Fix with a failing test first\n- [ ] Run the full suite on Linux")
        }
        return parts.joined(separator: "\n\n")
    }
}
#endif
