import Accessibility
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerDesign
@testable import EvenerUI

/// The row a launch or a message is drawn as: while its call is in flight
/// the working mark stands in its glyph's place.
@MainActor
struct AgentLinkRowTests {
    @Observable
    private final class MotionState {
        var reduceMotion = false
    }

    private struct MotionHarness<Content: View>: View {
        let state: MotionState
        @ViewBuilder let content: () -> Content

        var body: some View {
            content()
                .frame(width: 44, height: 44)
                .environment(\.accessibilityReduceMotion, state.reduceMotion)
                .environment(\.scenePhase, .active)
        }
    }

    @Test func onlyACallInFlightShowsTheWorkingMark() throws {
        let running = try link(status: "inProgress")
        let finished = try link(status: "completed")
        try #require(running.isRunning && !finished.isRunning)
        // A finished call shows its glyph, and draws the same every time. The
        // two rows say the same, so only the mark column can differ.
        #expect(try pixels(finished) == pixels(finished))
        #expect(try pixels(finished) != pixels(finished, symbol: "terminal"))
        #expect(try pixels(running) != pixels(finished))
    }

    @Test func workingMarkAnimatesOnlyWhenMotionIsAllowed() async throws {
        let state = MotionState()
        let (window, controller) = host(state) { StatusMark(.working) }
        defer { window.isHidden = true }

        #expect(try await waitUntil(controller) { hasRepeatingAnimation(in: controller.view.layer) })
        state.reduceMotion = true
        #expect(try await waitUntil(controller) { !hasRepeatingAnimation(in: controller.view.layer) })
        state.reduceMotion = false
        #expect(try await waitUntil(controller) { hasRepeatingAnimation(in: controller.view.layer) })
    }

    @Test func streamingCaretAnimatesOnlyWhenMotionIsAllowed() async throws {
        try #require(!AccessibilitySettings.prefersNonBlinkingTextInsertionIndicator)
        let state = MotionState()
        let (window, controller) = host(state) { StreamingCaret().frame(width: 8, height: 24) }
        defer { window.isHidden = true }

        #expect(try await waitUntil(controller) { hasRepeatingAnimation(in: controller.view.layer) })
        state.reduceMotion = true
        #expect(try await waitUntil(controller) { !hasRepeatingAnimation(in: controller.view.layer) })
        state.reduceMotion = false
        #expect(try await waitUntil(controller) { hasRepeatingAnimation(in: controller.view.layer) })
    }

    private func host<Content: View>(
        _ state: MotionState,
        @ViewBuilder content: @escaping () -> Content
    ) -> (UIWindow, UIHostingController<MotionHarness<Content>>) {
        let controller = UIHostingController(rootView: MotionHarness(state: state, content: content))
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 120, height: 120))
        window.windowScene = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first
        window.rootViewController = controller
        window.makeKeyAndVisible()
        return (window, controller)
    }

    private func waitUntil(
        _ controller: UIViewController,
        timeoutMilliseconds: Int = 1500,
        _ predicate: () -> Bool
    ) async throws -> Bool {
        let iterations = max(1, timeoutMilliseconds / 25)
        for _ in 0..<iterations {
            controller.view.layoutIfNeeded()
            CATransaction.flush()
            if predicate() { return true }
            try await Task.sleep(for: .milliseconds(25))
        }
        return predicate()
    }

    private func hasRepeatingAnimation(in layer: CALayer) -> Bool {
        if let keys = layer.animationKeys() {
            for key in keys {
                if let animation = layer.animation(forKey: key),
                   animation.repeatCount == .infinity || animation.repeatCount > 1 || animation.repeatDuration > 0
                {
                    return true
                }
            }
        }
        return layer.sublayers?.contains(where: hasRepeatingAnimation) ?? false
    }

    private func link(status: String) throws -> AgentLink {
        var item = ItemModel(id: "send", turnId: "turn", type: "commandExecution", text: "")
        item.toolName = "delegate_send"
        item.callId = "call_send"
        item.status = status
        item.argumentsJSON = #"{"content":"Is drain ordering safe now?","to":"dlg_02wMz5TxvSettleRace001"}"#
        let row = try #require(TranscriptRows.timeline(turns: [
            TurnModel(id: "turn", status: status, items: [item]),
        ]).first)
        guard case .activity(let activity) = row.content else { throw CocoaError(.coderInvalidValue) }
        let agent = InlineAgent(target: .transcript("local:child"), name: "settle-race")
        return try #require(AgentLink(activity, agents: [agent]))
    }

    private func pixels(_ link: AgentLink, symbol: String = "paperplane") throws -> Data {
        let row = AgentLinkRow(link: link, symbol: symbol, open: { _ in }, openEvidence: {})
            .frame(width: 320)
            .background(Color.white)
        let image = try #require(drawnPicture(of: row).cgImage)
        return try #require(image.dataProvider?.data as Data?)
    }
}
