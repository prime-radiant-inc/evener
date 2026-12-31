import SwiftUI

// MARK: Flat buttons

/// The primary action on a surface: a blue capsule with a contrasting label.
///
/// Allow on an approval, Send answers on a question, Start on a new session.
/// One per surface.
public struct InkButtonStyle: ButtonStyle {
    public init() {}

    public func makeBody(configuration: Configuration) -> some View {
        FlatButton(
            configuration: configuration,
            fill: Theme.accent,
            foreground: Theme.onAccent,
            shape: Capsule(),
            alignment: .center
        )
    }
}

/// The action beside the primary one: a wash of ink, ink label, capsule.
public struct QuietButtonStyle: ButtonStyle {
    public init() {}

    public func makeBody(configuration: Configuration) -> some View {
        FlatButton(
            configuration: configuration,
            fill: Theme.wash,
            foreground: Theme.ink,
            shape: Capsule(),
            alignment: .center
        )
    }
}

/// One of several answers offered together: a full-width row with its label
/// at the leading edge, so a stack of them reads as a list and a long answer
/// can wrap.
///
/// It acts only on a tap. A plain button also acts when a finger that
/// pressed it is dragged and lifted while still over it, which a scroll
/// view does not stop when it has nothing to scroll or the drag is
/// sideways. Answers sit in scrolling stacks, so a scroll or a swipe that
/// starts on one would answer.
public struct OptionButtonStyle: PrimitiveButtonStyle {
    private let selected: Bool

    public init(selected: Bool = false) {
        self.selected = selected
    }

    public func makeBody(configuration: Configuration) -> some View {
        TapOnlyOption(configuration: configuration, selected: selected)
    }
}

private struct TapOnlyOption: View {
    let configuration: PrimitiveButtonStyleConfiguration
    let selected: Bool

    @Environment(\.isEnabled) private var isEnabled

    var body: some View {
        let shape = RoundedRectangle(cornerRadius: Radius.block, style: .continuous)
        FlatButtonFace(
            label: configuration.label, isPressed: false,
            fill: selected ? Theme.accentTint : Theme.wash,
            foreground: Theme.ink, shape: shape, alignment: .leading
        )
        .overlay {
            if selected {
                shape.strokeBorder(Theme.accent, lineWidth: 1)
                    .allowsHitTesting(false)
            }
        }
        // A tap fails once the finger moves, and when a scroll takes the
        // touch.
        .onTapGesture {
            if isEnabled { configuration.trigger() }
        }
    }
}

extension ButtonStyle where Self == InkButtonStyle {
    /// The primary action on a surface.
    public static var ink: InkButtonStyle { InkButtonStyle() }
}

extension ButtonStyle where Self == QuietButtonStyle {
    /// The action beside the primary one.
    public static var quiet: QuietButtonStyle { QuietButtonStyle() }
}

extension PrimitiveButtonStyle where Self == OptionButtonStyle {
    /// One of several answers offered together.
    public static var option: OptionButtonStyle { OptionButtonStyle() }
}

/// What the flat styles share: the label's type, a tap target of at least
/// 44 points, and how a press and a disabled state look.
private struct FlatButton<S: Shape>: View {
    let configuration: ButtonStyleConfiguration
    let fill: Color
    let foreground: Color
    let shape: S
    let alignment: Alignment

    var body: some View {
        FlatButtonFace(
            label: configuration.label, isPressed: configuration.isPressed,
            fill: fill, foreground: foreground, shape: shape, alignment: alignment)
    }
}

/// How a flat button looks, whatever makes it act.
private struct FlatButtonFace<Label: View, S: Shape>: View {
    let label: Label
    let isPressed: Bool
    let fill: Color
    let foreground: Color
    let shape: S
    /// `.center` is an action: it hugs a short, heavy label. `.leading` is an
    /// answer: it fills the width, and its label is lighter because it may
    /// run to a sentence.
    let alignment: Alignment

    @Environment(\.isEnabled) private var isEnabled
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        let isAnswer = alignment == .leading
        label
            .textStyle(.control)
            .fontWeight(isAnswer ? .medium : .semibold)
            .multilineTextAlignment(isAnswer ? .leading : .center)
            .foregroundStyle(foreground)
            .padding(.horizontal, isAnswer ? Space.m : 20)
            .padding(.vertical, 11)
            .frame(maxWidth: isAnswer ? .infinity : nil, minHeight: Metrics.minimumTarget, alignment: alignment)
            .background(fill, in: shape)
            .contentShape(shape)
            .opacity(isEnabled ? (isPressed ? 0.7 : 1) : 0.35)
            .scaleEffect(isPressed && !reduceMotion ? 0.97 : 1)
            .animation(.easeOut(duration: 0.14), value: isPressed)
    }
}

// MARK: Round buttons

/// A round Liquid Glass button showing one symbol, for controls that float
/// over content, such as jump to latest.
///
/// It always carries a title as well as a symbol. VoiceOver reads the title,
/// and the large content viewer shows it.
public struct GlassIconButton: View {
    private let title: LocalizedStringResource
    private let systemImage: String
    private let action: () -> Void

    public init(_ title: LocalizedStringResource, systemImage: String, action: @escaping () -> Void) {
        self.title = title
        self.systemImage = systemImage
        self.action = action
    }

    public var body: some View {
        Button(action: action) {
            SymbolLabel(title: title, systemImage: systemImage)
                .labelStyle(.iconOnly)
                .font(.system(.body, design: .default, weight: .medium))
                .foregroundStyle(Theme.ink)
                .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                .contentShape(Circle())
        }
        .buttonStyle(.plain)
        .glassEffect(.regular.interactive(), in: Circle())
        .keepingRoundButtonSize(title: title, systemImage: systemImage)
    }
}

/// A round primary action showing one symbol, such as Send.
///
/// The disc is smaller than the tap target around it, so it nests in the
/// corner of a `ComposerCapsule` with an even rim.
public struct InkIconButton: View {
    private let title: LocalizedStringResource
    private let systemImage: String
    private let action: () -> Void

    public init(_ title: LocalizedStringResource, systemImage: String, action: @escaping () -> Void) {
        self.title = title
        self.systemImage = systemImage
        self.action = action
    }

    public var body: some View {
        Button(action: action) {
            SymbolLabel(title: title, systemImage: systemImage)
                .labelStyle(.iconOnly)
        }
        .buttonStyle(InkDiscButtonStyle())
        .keepingRoundButtonSize(title: title, systemImage: systemImage)
    }
}

private struct SymbolLabel: View {
    let title: LocalizedStringResource
    let systemImage: String

    var body: some View {
        Label {
            Text(title)
        } icon: {
            Image(systemName: systemImage)
        }
    }
}

extension View {
    /// A round button keeps its size at every text size, as the system's bar
    /// buttons do, so it never crowds the content it floats over or outgrows
    /// the composer's corner. Its symbol grows with the text only as far as
    /// still fits, and at the accessibility sizes a long press shows the
    /// symbol and its title large instead.
    fileprivate func keepingRoundButtonSize(title: LocalizedStringResource, systemImage: String) -> some View {
        dynamicTypeSize(...DynamicTypeSize.xxxLarge)
            .accessibilityShowsLargeContentViewer {
                SymbolLabel(title: title, systemImage: systemImage)
            }
    }
}

private struct InkDiscButtonStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        InkDisc(configuration: configuration)
    }
}

private struct InkDisc: View {
    let configuration: ButtonStyleConfiguration

    // With the 44 point target around it this leaves a 5 point rim, which
    // makes the disc concentric with a `ComposerCapsule` corner.
    private static let diameter: CGFloat = 34

    @Environment(\.isEnabled) private var isEnabled
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        configuration.label
            .font(.system(.subheadline, design: .default, weight: .bold))
            .foregroundStyle(Theme.onAccent)
            .frame(width: Self.diameter, height: Self.diameter)
            .background(Theme.accent, in: Circle())
            .opacity(isEnabled ? (configuration.isPressed ? 0.7 : 1) : 0.35)
            .scaleEffect(configuration.isPressed && !reduceMotion ? 0.94 : 1)
            .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
            .contentShape(Rectangle())
            .animation(.easeOut(duration: 0.14), value: configuration.isPressed)
    }
}
