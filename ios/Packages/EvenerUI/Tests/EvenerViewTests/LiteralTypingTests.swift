import SwiftUI
import Testing
import UIKit
@testable import EvenerUI

/// The keyboard leaves hyphens and quotes as they are typed, in a field
/// SwiftUI makes of one line or of several.
@MainActor
struct LiteralTypingTests {
    @Test(arguments: [Axis.horizontal, .vertical])
    func aFieldKeepsHyphensAndQuotesOnceEditingBegins(axis: Axis) throws {
        let typing = LiteralTyping()
        let controller = UIHostingController(rootView: TextField("Field", text: .constant(""), axis: axis))
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 400))
        window.rootViewController = controller
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        for _ in 0..<20 {
            RunLoop.main.run(until: Date().addingTimeInterval(0.01))
            controller.view.layoutIfNeeded()
        }

        let field = try #require(Self.input(in: controller.view))
        try #require(field.becomeFirstResponder())
        let (dashes, quotes) = switch field {
        case let field as UITextField: (field.smartDashesType, field.smartQuotesType)
        case let field as UITextView: (field.smartDashesType, field.smartQuotesType)
        default: (UITextSmartDashesType.default, UITextSmartQuotesType.default)
        }
        #expect(dashes == .no)
        #expect(quotes == .no)
        withExtendedLifetime(typing) {}
    }

    private static func input(in view: UIView) -> UIView? {
        if view is UITextField || view is UITextView { return view }
        return view.subviews.lazy.compactMap { input(in: $0) }.first
    }
}
