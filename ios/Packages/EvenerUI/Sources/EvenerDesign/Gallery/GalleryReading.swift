#if DEBUG
import EvenerMarkdown
import SwiftUI

/// The frame the reading pages share: one scrolling column on paper, lazy
/// the way a transcript is, with the page margin on each side.
///
/// Launched with `-galleryScroll <points>`, a page opens scrolled that far
/// down, for capturing what lies below its first screen.
private struct ReadingPage<Content: View>: View {
    let title: String
    @ViewBuilder let content: Content

    @State private var position = ScrollPosition(edge: .top)

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                content
            }
            .padding(.horizontal, Metrics.pageMargin)
            .padding(.vertical, 16)
        }
        .scrollPosition($position)
        .task {
            let offset = UserDefaults.standard.double(forKey: "galleryScroll")
            guard offset > 0 else { return }
            // Once the page's content has been parsed and laid out.
            try? await Task.sleep(for: .milliseconds(500))
            position.scrollTo(y: offset)
        }
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .navigationTitle(Text(verbatim: title))
        .toolbarTitleDisplayMode(.inline)
    }
}

private struct PageCaption: View {
    let text: String

    var body: some View {
        Text(verbatim: text)
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
            .padding(.top, 26)
            .padding(.bottom, 8)
    }
}

/// A long reply with headings, lists, a quote, a table, and several code blocks.
struct GalleryReading: View {
    @State private var content = MarkdownContent()

    var body: some View {
        ReadingPage(title: "A long reply") {
            MarkdownRows(content)
        }
        .task {
            content.update(ReadingSamples.longReply, isStreaming: false)
        }
    }
}

/// A diff across two files, and an edit that came without line numbers.
struct GalleryDiff: View {
    var body: some View {
        ReadingPage(title: "A diff") {
            Text(verbatim: "Drain now waits for every cleanup it started, and a test holds it to that.")
                .textStyle(.prose)
                .foregroundStyle(Theme.ink)
                .padding(.bottom, 18)
            DiffView(ReadingSamples.diff)
            PageCaption(text: "An edit, which has no line numbers")
            DiffView(ReadingSamples.editDiff)
        }
    }
}

/// Command output in color: a failing test run, a passing check, and a log
/// long enough to be cut short.
struct GalleryOutput: View {
    var body: some View {
        ReadingPage(title: "Command output") {
            CommandOutputView(ReadingSamples.testOutput, command: "swift test --filter DrainTests", exitStatus: 1)
            PageCaption(text: "A run that passed")
            CommandOutputView(ReadingSamples.buildOutput, command: "cargo run --release -- --check", exitStatus: 0)
            PageCaption(text: "A long log, still running")
            CommandOutputView(ReadingSamples.longOutput, command: "make test")
        }
    }
}

/// A reply arriving a few words at a time, the way a hub streams it.
///
/// Launched with `-galleryMeasure YES`, it reports how the frames went
/// while the reply streamed, over the bottom of the page and on standard
/// output.
struct GalleryStreaming: View {
    @State private var content = MarkdownContent()
    @State private var run = 0
    @State private var recorder = GalleryFrameRecorder()
    @State private var report: String?

    var body: some View {
        ReadingPage(title: "A reply streaming") {
            PersonBubbleSample(text: "Why does the composer sometimes restore a draft with missing attachments?")
                .padding(.bottom, 22)
            MarkdownRows(content)
        }
        .defaultScrollAnchor(.bottom)
        .safeAreaInset(edge: .bottom) {
            GalleryMeasureReport(report: report)
        }
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) {
                Button {
                    run += 1
                } label: {
                    Label {
                        Text(verbatim: "Replay")
                    } icon: {
                        Image(systemName: "arrow.counterclockwise")
                    }
                }
            }
        }
        .task(id: run) {
            guard GalleryFrameRecorder.isRequested else {
                await stream(ReadingSamples.streamingReply)
                return
            }
            let report = await recorder.record {
                await stream(ReadingSamples.streamingReply)
            }
            self.report = report
            print("GALLERY STREAMING: \(report)")
        }
    }

    /// Feeds the reply in the uneven pieces a model produces: a few
    /// characters at a time, some thirty times a second.
    private func stream(_ reply: String) async {
        var source = ""
        var rest = Substring(reply)
        var step = 0
        content.update("", isStreaming: true)
        while !rest.isEmpty, !Task.isCancelled {
            let size = 3 + (step * 7) % 9
            source += rest.prefix(size)
            rest = rest.dropFirst(size)
            step += 1
            content.update(source, isStreaming: true)
            try? await Task.sleep(for: .milliseconds(33))
        }
        if !Task.isCancelled { content.update(reply, isStreaming: false) }
    }
}
#endif
