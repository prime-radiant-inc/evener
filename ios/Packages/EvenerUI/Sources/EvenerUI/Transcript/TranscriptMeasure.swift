#if DEBUG
import EvenerCore
import EvenerDesign
import QuartzCore
import SwiftUI

// How the transcript measures its own scrolling, in a debug build launched
// with `-transcriptMeasure YES`. From the moment the person sends a message,
// it records when each frame is delivered for the seconds the reply takes to
// stream, and then says how they went: over the top of the transcript, and
// on standard output. A UI test sends the message and flicks the transcript
// meanwhile, so what is measured is a finger's scrolling, not a program's.

/// Records when each frame is delivered.
///
/// A display link fires once a frame when the main thread is free to take
/// it. When a row is slow to build, the main thread is late for a frame or
/// more, and the gap to the next delivery shows it.
@MainActor
private final class FrameMeter: NSObject {
    private var link: CADisplayLink?
    private var timestamps: [CFTimeInterval] = []

    func start() {
        timestamps = []
        let link = CADisplayLink(target: self, selector: #selector(tick))
        link.add(to: .main, forMode: .common)
        self.link = link
    }

    /// Stops, and says how the frames went. A frame counts as late when it
    /// came more than half a frame behind the usual one.
    func stop() -> String {
        link?.invalidate()
        link = nil
        let gaps = zip(timestamps.dropFirst(), timestamps).map { ($0 - $1) * 1000 }
        let intervals = gaps.sorted()
        guard let longest = intervals.last, let longestIndex = gaps.firstIndex(of: longest) else { return "no frames" }
        let median = intervals[intervals.count / 2]
        let late = intervals.count { $0 > median * 1.5 }
        let percentile95 = intervals[min(intervals.count - 1, intervals.count * 95 / 100)]
        func milliseconds(_ value: Double) -> String { value.formatted(.number.precision(.fractionLength(1))) }
        return "\(intervals.count) frames · median \(milliseconds(median)) ms · p95 \(milliseconds(percentile95)) ms"
            + " · longest \(milliseconds(longest)) ms at +\(milliseconds(timestamps[longestIndex] - timestamps[0])) s · \(late) late"
    }

    @objc private func tick(_ link: CADisplayLink) {
        timestamps.append(link.timestamp)
    }
}

/// The two numbers that say whether content arriving above the reader moved
/// what they were reading: how tall the content is, and how far down it the
/// reader is.
private struct ScrollExtent: Equatable {
    var contentHeight: CGFloat
    var offset: CGFloat
}

/// Measures the frames of the seconds after each send, and notes each older
/// page that arrived above the reader, when asked to. Apply it to the
/// transcript's scroll view.
struct TranscriptMeasurement: ViewModifier {
    let presentation: TranscriptPresentation
    let topID: () -> String?

    @State private var lastTop: String?
    @State private var meter = FrameMeter()
    @State private var report: String?
    /// Each time the content grew at the top: by how much, and how far the
    /// reader's place moved on the screen because of it. Zero is no jump.
    @State private var prepends: [String] = []
    /// The first block before the last change, to tell growth at the top
    /// from growth at the end.
    @State private var topBlock: String?

    private static let isRequested = UserDefaults.standard.bool(forKey: "transcriptMeasure")
    private static let seconds = 12

    func body(content: Content) -> some View {
        if Self.isRequested {
            content
                .onScrollGeometryChange(for: ScrollExtent.self) { geometry in
                    ScrollExtent(contentHeight: geometry.contentSize.height, offset: geometry.contentOffset.y)
                } action: { old, new in
                    let top = presentation.blocks.first?.id
                    defer { topBlock = top }
                    let grew = new.contentHeight - old.contentHeight
                    guard abs(grew) > 1, topBlock != nil, top != topBlock else { return }
                    // The reader's place holds when the offset changed by as
                    // much as the content above it did.
                    let moved = grew - (new.offset - old.offset)
                    let line = "\(Int(grew)) pt above, place moved \(Int(moved.rounded())) pt, now \(presentation.blocks.count) blocks"
                    prepends.append(line)
                    print("TRANSCRIPT PREPEND: \(line)")
                    let before = lastTop
                    Task { @MainActor in
                        try? await Task.sleep(for: .milliseconds(150))
                        let blocks = presentation.blocks
                        let was = before.flatMap { id in blocks.firstIndex { $0.id == id } }
                        let after = topID().flatMap { id in blocks.firstIndex { $0.id == id } }
                        prepends.append("top block \(was.map(String.init) ?? "?") → \(after.map(String.init) ?? "?")")
                    }
                }
                .onScrollGeometryChange(for: CGFloat.self, of: \.contentOffset.y) { _, _ in
                    lastTop = topID()
                }
                .safeAreaInset(edge: .top, spacing: 0) {
                    VStack(alignment: .leading, spacing: 4) {
                        if let report {
                            Text(verbatim: report)
                                .accessibilityIdentifier("transcript.measure")
                        }
                        if !prepends.isEmpty {
                            Text(verbatim: prepends.joined(separator: "\n"))
                                .accessibilityIdentifier("transcript.measure.prepends")
                        }
                    }
                    .textStyle(.caption)
                    .foregroundStyle(Theme.onInk)
                    .padding(.horizontal, 14)
                    .padding(.vertical, report == nil && prepends.isEmpty ? 0 : 10)
                    .background(Theme.ink, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
                    .padding(.horizontal, Metrics.pageMargin)
                }
                .task(id: presentation.sends) {
                    guard presentation.sends > 0 else { return }
                    report = nil
                    let blocksBefore = presentation.blocks.count
                    meter.start()
                    try? await Task.sleep(for: .seconds(Self.seconds))
                    let frames = meter.stop()
                    let line = "\(frames) · \(blocksBefore) to \(presentation.blocks.count) blocks · \(Self.seconds) s"
                    report = line
                    print("TRANSCRIPT SCROLL: \(line)")
                }
        } else {
            content
        }
    }
}
#endif
