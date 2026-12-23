import Accessibility
import SwiftUI
import UIKit

/// The inset surface that code, a diff, and command output sit in: a quiet
/// header with what the block is and a control that copies it, the block
/// itself, and, when the block is long, a control that shows the rest.
///
/// A long block shows only its first lines until asked, so a whole file in
/// a reply does not push the conversation around it off the screen.
struct BlockSurface<Label: View, Content: View>: View {
    /// The text the copy control puts on the pasteboard.
    let copies: String
    let copyLabel: LocalizedStringResource
    /// Whether the block has anything to say in a header. A block with
    /// nothing to say has no header: its copy control sits over its top
    /// corner, so a line or two of plain text stays a line or two tall.
    let hasLabel: Bool
    /// How many lines the block holds back, or zero when it shows them all.
    let hiddenLineCount: Int
    let lineCount: Int
    var style: BlockSurfaceStyle = .inset
    @Binding var isExpanded: Bool
    @ViewBuilder let label: Label
    @ViewBuilder let content: Content
    @Environment(\.wrapsToolContent) private var wraps

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if hasLabel {
                HStack(alignment: .center, spacing: 8) {
                    label
                        .frame(maxWidth: .infinity, alignment: .leading)
                    CopyButton(copyLabel, copies: copies)
                }
                .padding(.leading, BlockMetrics.inset)
                content
            } else {
                content
                    .padding(.top, BlockMetrics.inset - 2)
                    .overlay(alignment: .topTrailing) {
                        CopyButton(copyLabel, copies: copies)
                            .padding(.leading, 18)
                            .background {
                                // Text that scrolls under the control fades out before
                                // it. Wrapped text reserves the control's width instead,
                                // and the fade would dim the end of a full first line.
                                if !wraps {
                                    LinearGradient(
                                        colors: [Theme.inset.opacity(0), Theme.inset],
                                        startPoint: .leading,
                                        endPoint: UnitPoint(x: 0.4, y: 0.5)
                                    )
                                    .accessibilityHidden(true)
                                }
                            }
                    }
            }
            if hiddenLineCount > 0 || isExpanded {
                Hairline()
                ExpandButton(isExpanded: $isExpanded, lineCount: lineCount)
                    .accessibilityIdentifier("markdown.block.expand")
            }
        }
        .background {
            if style == .inset { Theme.inset }
        }
        .clipShape(style == .inset
            ? AnyShape(RoundedRectangle(cornerRadius: Radius.block, style: .continuous))
            : AnyShape(Rectangle()))
    }
}

/// The background treatment for a code or terminal reading.
public enum BlockSurfaceStyle: Sendable, Equatable {
    case inset
    case plain
}

extension EnvironmentValues {
    /// Tool evidence follows the width of the reading column, even for
    /// command output, file contents and Markdown nested inside a result.
    @Entry public var wrapsToolContent = false
    /// What the content sits on, which a wide table fades into at its edges.
    @Entry public var contentGround = Theme.paper

    /// Whether code, diff and output blocks show every line at once, with
    /// no preview and no control to show the rest.
    @Entry var blocksShowEveryLine = false
    /// Whether the block below is open in full, when the view around it keeps
    /// that. It serves one block, so set it only around a single one.
    @Entry public var keptBlockExpansion: Binding<Bool>?
}

extension View {
    /// Shows every line of the code, diff and output blocks in this view at
    /// once. For a screen given over to one call's evidence, where the
    /// preview a transcript needs would only cost the person a tap.
    public func blocksShowEveryLine() -> some View {
        environment(\.blocksShowEveryLine, true)
    }
}

enum BlockMetrics {
    /// The inset from the surface's edge to its text.
    static let inset: CGFloat = 12

    /// A block longer than this many lines is cut to `previewLines` until
    /// the person asks for all of it.
    static let lineLimit = 24
    static let previewLines = 16
}

/// Whether a long block is open in full: the value the view around it keeps,
/// when it keeps one, and the block's own otherwise.
@propertyWrapper
struct BlockExpansion: DynamicProperty {
    @State private var own = false
    @Environment(\.keptBlockExpansion) private var kept

    var wrappedValue: Bool { kept?.wrappedValue ?? own }
    var projectedValue: Binding<Bool> { kept ?? $own }
}

/// The label in a block's header: what language the code is in, or which
/// file a diff changes.
struct BlockLabel: View {
    let text: String
    var ink = Theme.inkTertiary

    var body: some View {
        Text(verbatim: text)
            .font(.system(.caption, design: .monospaced, weight: .regular))
            .foregroundStyle(ink)
            .lineLimit(1)
            // A path is told by its end: the file's name.
            .truncationMode(.head)
    }
}

/// Copies a block. The mark turns to a check for a moment, so the person
/// sees that it took.
struct CopyButton: View {
    private let label: LocalizedStringResource
    private let copies: String

    @State private var copiedAt: Date?

    init(_ label: LocalizedStringResource, copies: String) {
        self.label = label
        self.copies = copies
    }

    var body: some View {
        Button {
            UIPasteboard.general.string = copies
            copiedAt = .now
            AccessibilityNotification.Announcement(String(localized: "Copied", comment: "VoiceOver announcement after a block was copied.")).post()
        } label: {
            Label {
                Text(label)
            } icon: {
                Image(systemName: copiedAt == nil ? "square.on.square" : "checkmark")
                    .contentTransition(.symbolEffect(.replace))
            }
            .labelStyle(.iconOnly)
            .font(.system(.footnote, design: .default, weight: .medium))
            .foregroundStyle(copiedAt == nil ? Theme.inkTertiary : Theme.ink)
            .frame(width: Metrics.minimumTarget, height: BlockMetrics.headerHeight)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        // The control is small beside the code it copies; its target is not.
        .frame(height: BlockMetrics.headerHeight)
        .task(id: copiedAt) {
            guard copiedAt != nil else { return }
            try? await Task.sleep(for: .seconds(1.6))
            if !Task.isCancelled { copiedAt = nil }
        }
        .dynamicTypeSize(...DynamicTypeSize.accessibility1)
        .accessibilityShowsLargeContentViewer {
            Label {
                Text(label)
            } icon: {
                Image(systemName: "square.on.square")
            }
        }
    }
}

extension BlockMetrics {
    /// A header is as tall as a tap target, so its copy control needs no
    /// room beyond it.
    static let headerHeight: CGFloat = Metrics.minimumTarget
}

/// Shows the rest of a long block, or folds it back to its first lines.
private struct ExpandButton: View {
    @Binding var isExpanded: Bool
    let lineCount: Int

    var body: some View {
        Button {
            isExpanded.toggle()
        } label: {
            HStack(spacing: 6) {
                if isExpanded {
                    Text("Show fewer lines", comment: "Button under a long code block: folds it back to its first lines.")
                } else {
                    Text("Show all \(lineCount) lines", comment: "Button under a long code block: shows the whole block. The variable is the number of lines.")
                }
                Image(systemName: "chevron.down")
                    .rotationEffect(.degrees(isExpanded ? 180 : 0))
                    .accessibilityHidden(true)
            }
            .textStyle(.caption)
            .fontWeight(.medium)
            .foregroundStyle(Theme.inkSecondary)
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }
}
