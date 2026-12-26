import SwiftUI
import Testing
import UIKit
@testable import EvenerDesign
@testable import EvenerUI

/// What a row still answers a touch with while the page is pulled aside for
/// the times.
@MainActor
struct TimePullTests {
    /// Says whether a control standing where it does is enabled.
    private struct Probe: View {
        let report: (Bool) -> Void
        @Environment(\.isEnabled) private var isEnabled

        var body: some View {
            Color.clear.onChange(of: isEnabled, initial: true) { report(isEnabled) }
        }
    }

    /// Draws a row 320 points wide until its layout has settled.
    private func draw(_ row: some View, reveal: CGFloat) {
        let controller = UIHostingController(rootView: row
            .modifier(TranscriptTime(timestamp: nil))
            .environment(\.transcriptTimeReveal, reveal)
            .frame(width: 320))
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 200))
        window.rootViewController = controller
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        for _ in 0..<10 {
            RunLoop.main.run(until: Date().addingTimeInterval(0.01))
            controller.view.layoutIfNeeded()
        }
    }

    /// Whether a sideways scroller itself is enabled, whatever it holds.
    private func scrollerIsEnabled(contentWidth: CGFloat, reveal: CGFloat) throws -> Bool {
        var enabled: Bool?
        draw(
            ScrollView(.horizontal) { Color.clear.frame(width: contentWidth, height: 40) }
                .background(Probe { enabled = $0 })
                .modifier(SidewaysPan()),
            reveal: reveal)
        return try #require(enabled)
    }

    /// Whether a control inside a sideways scroller is enabled.
    private func contentIsEnabled(contentWidth: CGFloat, reveal: CGFloat) throws -> Bool {
        var enabled: Bool?
        draw(
            SidewaysScroll(ground: Theme.paper) {
                Probe { enabled = $0 }.frame(width: contentWidth, height: 40)
            },
            reveal: reveal)
        return try #require(enabled)
    }

    @Test func thePullDistinguishesTheSameTimeOnDifferentDays() throws {
        let calendar = Calendar(identifier: .gregorian)
        func row(day: Int, reveal: CGFloat) throws -> Data {
            let stamp = try #require(calendar.date(from: DateComponents(year: 2020, month: 1, day: day, hour: 12)))
            let view = Color.white.frame(width: 320, height: 44)
                .modifier(TranscriptTime(timestamp: stamp))
                .environment(\.transcriptTimeReveal, reveal)
            return try #require(drawnPicture(of: view).pngData())
        }
        #expect(try row(day: 14, reveal: 0) == row(day: 15, reveal: 0))
        #expect(try row(day: 14, reveal: 100) != row(day: 15, reveal: 100))
    }

    @Test func aScrollerOfWideContentStillScrollsDuringThePull() throws {
        #expect(try scrollerIsEnabled(contentWidth: 600, reveal: 30))
    }

    @Test func aScrollerOfContentThatFitsIsDisabledDuringThePull() throws {
        #expect(try !scrollerIsEnabled(contentWidth: 200, reveal: 30))
        #expect(try scrollerIsEnabled(contentWidth: 200, reveal: 0))
    }

    @Test(arguments: [200, 600] as [CGFloat]) func whatAScrollerHoldsIsDisabledDuringThePull(width: CGFloat) throws {
        #expect(try !contentIsEnabled(contentWidth: width, reveal: 30))
        #expect(try contentIsEnabled(contentWidth: width, reveal: 0))
    }
}
