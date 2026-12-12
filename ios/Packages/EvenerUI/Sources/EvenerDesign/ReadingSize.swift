import SwiftUI
import UIKit

extension EnvironmentValues {
    @Entry public var readingTextScale: CGFloat = 1
    @Entry public var readingCodeScale: CGFloat = 1
    /// Native text editors and the transcript’s keyboard scroll use the same body metrics.
    public var readingBodyFont: UIFont {
        let traits = UITraitCollection(preferredContentSizeCategory: UIContentSizeCategory(dynamicTypeSize))
        let font = UIFont.preferredFont(forTextStyle: .body, compatibleWith: traits)
        return font.withSize(font.pointSize * readingTextScale)
    }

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
    func inlineCodeFont(_ size: InlineCodeSize) -> Font {
        let category = UIContentSizeCategory(self)
        let traits = UITraitCollection(preferredContentSizeCategory: category)
        let points = UIFont.preferredFont(forTextStyle: size.uiTextStyle, compatibleWith: traits).pointSize
        return .system(size: points, design: .monospaced)
    }
}

/// How large code inside text is set: SF Mono a size under the text
/// around it, where its taller letters sit level with New York's.
enum InlineCodeSize: Sendable {
    /// Under prose: subheadline.
    case underProse
    /// Under an aside: footnote.
    case underAside

    var textStyle: Font.TextStyle {
        switch self {
        case .underProse: .subheadline
        case .underAside: .footnote
        }
    }

    var uiTextStyle: UIFont.TextStyle {
        switch self {
        case .underProse: .subheadline
        case .underAside: .footnote
        }
    }
}
