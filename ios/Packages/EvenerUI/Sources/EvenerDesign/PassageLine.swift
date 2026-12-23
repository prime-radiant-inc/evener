import SwiftUI

/// Tags the run of a text a reader was brought to, so the view that draws
/// the text can say which of its lines holds it.
public enum PassageAttribute: AttributedStringKey {
    public typealias Value = Bool
    public static let name = "EvenerDesign.Passage"
}

/// The part of a drawn text from its start through the line that holds its
/// tagged run. The bottom of these bounds is the bottom of that line. In a
/// code block they are as wide as the block must be to show the run's end.
public struct PassageLine: PreferenceKey {
    public static let defaultValue: Anchor<CGRect>? = nil

    public static func reduce(value: inout Anchor<CGRect>?, nextValue: () -> Anchor<CGRect>?) {
        value = value ?? nextValue()
    }
}

extension View {
    /// Reports the `PassageLine` of `text`, which this view draws. Set the
    /// text's style after this, so it reaches both.
    ///
    /// A drawn text does not say which line a character landed on. The text
    /// up to the end of its tagged run, set again unseen at the same width,
    /// breaks its lines at the same words, and so ends on that line.
    public func passageLine(in text: AttributedString) -> some View {
        background(alignment: .topLeading) {
            if let end = text.runs.last(where: { $0[PassageAttribute.self] == true })?.range.upperBound {
                Text(AttributedString(text[..<end]))
                    .fixedSize(horizontal: false, vertical: true)
                    .hidden()
                    // The streaming caret trails the last layout it is told of.
                    .transformPreference(Text.LayoutKey.self) { $0 = [] }
                    .anchorPreference(key: PassageLine.self, value: .bounds) { $0 }
            }
        }
    }
}
