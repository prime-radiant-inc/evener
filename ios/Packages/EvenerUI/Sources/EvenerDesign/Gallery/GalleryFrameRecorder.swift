#if DEBUG
import QuartzCore
import SwiftUI

/// Records when each frame is delivered while something runs, for the
/// gallery pages that measure themselves.
///
/// A display link fires once a frame when the main thread is free to take
/// it. When a row is slow to build, the main thread is late for a frame or
/// more, and the gap to the next delivery shows it.
@MainActor
final class GalleryFrameRecorder: NSObject {
    private var link: CADisplayLink?
    private var timestamps: [CFTimeInterval] = []
    private var onFrame: ((CFTimeInterval) -> Void)?

    /// Whether the app was launched with `-galleryMeasure YES`.
    static let isRequested = UserDefaults.standard.bool(forKey: "galleryMeasure")

    /// Records frames until `body` returns, and says how they went.
    ///
    /// - Parameter onFrame: Called each frame with the seconds since the
    ///   first one.
    func record(onFrame: ((TimeInterval) -> Void)? = nil, during body: () async -> Void) async -> String {
        timestamps = []
        var first: CFTimeInterval?
        self.onFrame = { timestamp in
            let began = first ?? timestamp
            first = began
            onFrame?(timestamp - began)
        }
        let link = CADisplayLink(target: self, selector: #selector(tick))
        link.add(to: .main, forMode: .common)
        self.link = link
        await body()
        link.invalidate()
        self.link = nil
        self.onFrame = nil
        return Self.summary(of: timestamps)
    }

    @objc private func tick(_ link: CADisplayLink) {
        timestamps.append(link.timestamp)
        onFrame?(link.timestamp)
    }

    /// A frame counts as late when it came more than half a frame behind.
    private static func summary(of timestamps: [CFTimeInterval]) -> String {
        let intervals = zip(timestamps.dropFirst(), timestamps).map { ($0 - $1) * 1000 }.sorted()
        guard let longest = intervals.last else { return "no frames" }
        let median = intervals[intervals.count / 2]
        let late = intervals.count { $0 > median * 1.5 }
        let percentile95 = intervals[min(intervals.count - 1, intervals.count * 95 / 100)]
        func milliseconds(_ value: Double) -> String { value.formatted(.number.precision(.fractionLength(1))) }
        return "\(intervals.count) frames · median \(milliseconds(median)) ms · p95 \(milliseconds(percentile95)) ms"
            + " · longest \(milliseconds(longest)) ms · \(late) late"
    }
}

/// How a measured run went, over the bottom of the page that ran it.
struct GalleryMeasureReport: View {
    let report: String?

    var body: some View {
        if let report {
            Text(verbatim: report)
                .textStyle(.caption)
                .foregroundStyle(Theme.onInk)
                .padding(.horizontal, 14)
                .padding(.vertical, 10)
                .background(Theme.ink, in: RoundedRectangle(cornerRadius: Radius.block, style: .continuous))
                .padding(.horizontal, Metrics.pageMargin)
        }
    }
}
#endif
