import SwiftUI
import UIKit

extension EnvironmentValues {
    @Entry public var readingTextScale: CGFloat = 1
    @Entry public var readingCodeScale: CGFloat = 1
    /// The spacing chosen for transcript blocks, Markdown paragraphs and lists.
    @Entry public var comfortableSpacing = true
    /// An absolute size so nested code views apply the preference exactly once.
    @Entry public var readingCodeDynamicType: DynamicTypeSize?
}

extension View {
    /// Applies the code size to a code view and its measuring geometry.
    public func readingCodeSize() -> some View {
        modifier(CodeSize())
    }
}

private struct CodeSize: ViewModifier {
    @Environment(\.dynamicTypeSize) private var textSize
    @Environment(\.readingCodeDynamicType) private var codeSize

    func body(content: Content) -> some View {
        content.dynamicTypeSize(codeSize ?? textSize)
    }
}

extension DynamicTypeSize {
    /// Code embedded in prose needs its own font without resizing the sentence.
    var inlineCodeFont: Font {
        let category = UIContentSizeCategory(self)
        let traits = UITraitCollection(preferredContentSizeCategory: category)
        let size = UIFont.preferredFont(forTextStyle: .subheadline, compatibleWith: traits).pointSize
        return .system(size: size, design: .monospaced)
    }
}
