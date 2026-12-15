import SwiftUI

/// The composer's Liquid Glass capsule: Add, a field that grows with its
/// text, and the action at its trailing edge.
///
/// At rest it is one capsule 44 points tall. Once the field is active it
/// opens upward: the field takes the full capsule width, and Add, any footer
/// indicators, and the action share the bottom row, where an `InkIconButton`
/// stays concentric with the capsule corner.
public struct ComposerCapsule<Add: View, Field: View, Action: View, Footer: View>: View {
    private let stacksField: Bool
    @State private var footerHeight: CGFloat = Metrics.minimumTarget
    @State private var actionWidth: CGFloat = Metrics.minimumTarget
    private let add: Add
    private let field: Field
    private let action: Action
    private let footer: Footer

    public init(
        stacksField: Bool,
        @ViewBuilder add: () -> Add, @ViewBuilder field: () -> Field,
        @ViewBuilder action: () -> Action, @ViewBuilder footer: () -> Footer
    ) {
        self.stacksField = stacksField
        self.add = add()
        self.field = field()
        self.action = action()
        self.footer = footer()
    }

    public var body: some View {
        ZStack(alignment: .bottom) {
            field
                .textStyle(.message)
                .foregroundStyle(Theme.ink)
                .padding(.top, 11)
                .padding(.bottom, stacksField ? footerHeight + 2 : 11)
                .padding(.leading, stacksField ? 16 : Metrics.minimumTarget)
                .padding(.trailing, stacksField ? 16 : max(Metrics.minimumTarget, actionWidth))
                .frame(maxWidth: .infinity, alignment: .leading)
            HStack(alignment: .center, spacing: 0) {
                addControl
                HStack(alignment: .center, spacing: 0) {
                    footer
                    action
                        .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { actionWidth = $0 }
                }
                .frame(maxWidth: .infinity, alignment: .trailing)
            }
            .frame(maxWidth: .infinity)
            .frame(minHeight: Metrics.minimumTarget)
            .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { footerHeight = $0 }
        }
        .frame(minHeight: Metrics.minimumTarget)
        .glassEffect(.regular, in: RoundedRectangle(cornerRadius: Metrics.minimumTarget / 2, style: .continuous))
    }

    private var addControl: some View {
        add
            .labelStyle(.iconOnly)
            .buttonStyle(.plain)
            .foregroundStyle(Theme.ink)
            .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
    }
}

extension ComposerCapsule where Footer == EmptyView {
    public init(@ViewBuilder add: () -> Add, @ViewBuilder field: () -> Field, @ViewBuilder action: () -> Action) {
        self.init(stacksField: false, add: add, field: field, action: action) { EmptyView() }
    }
}

/// A session that needs the person, as a card: what it is waiting for, and
/// the buttons that resolve it.
///
/// The surface is calm. The status mark and the state word beside it are the
/// only color on the card; the session's name and everything in `content`
/// stay in ink.
public struct NeedsYouCard<Content: View, Actions: View>: View {
    private let signal: Signal
    private let state: Text
    private let session: Text
    private let project: Text?
    private let age: Text?
    private let open: (() -> Void)?
    private let content: Content
    private let actions: Actions

    /// - Parameters:
    ///   - signal: `.needsYou` for a question or an approval, `.failed` for a
    ///     session that failed.
    ///   - state: The state word: Question, Approval, Failed.
    ///   - session: The session's name.
    ///   - project: The project where the session runs.
    ///   - age: How long the session has been waiting.
    ///   - open: Opens the session. With it, everything on the card above
    ///     its actions is one button, which VoiceOver reads as one element.
    ///   - content: What the session is waiting for.
    ///   - actions: The buttons that resolve it.
    public init(
        _ signal: Signal = .needsYou,
        state: Text,
        session: Text,
        project: Text? = nil,
        age: Text? = nil,
        open: (() -> Void)? = nil,
        @ViewBuilder content: () -> Content,
        @ViewBuilder actions: () -> Actions
    ) {
        self.signal = signal
        self.state = state
        self.session = session
        self.project = project
        self.age = age
        self.open = open
        self.content = content()
        self.actions = actions()
    }

    public var body: some View {
        let shape = RoundedRectangle(cornerRadius: Metrics.surfaceCorner, style: .continuous)
        VStack(alignment: .leading, spacing: 14) {
            if let open {
                Button(action: open) { waitingFor }
                    .buttonStyle(CardBodyButtonStyle())
            } else {
                waitingFor
            }
            actions
        }
        .padding(16)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Theme.raised, in: shape)
        .overlay { shape.strokeBorder(Theme.hairline, lineWidth: 1) }
    }

    /// The card above its actions: which session, and what it waits for.
    private var waitingFor: some View {
        VStack(alignment: .leading, spacing: 8) {
            NeedsYouCardHeader(signal: signal, state: state, project: project, age: age)
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                session
                    .textStyle(.rowTitle)
                    .foregroundStyle(Theme.ink)
                    .frame(maxWidth: .infinity, alignment: .leading)
                if open != nil {
                    Image(systemName: "chevron.forward")
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(Theme.inkTertiary)
                        .accessibilityHidden(true)
                }
            }
            content
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

/// A card's body as a button: it keeps the card's own type and color, and
/// dims while pressed.
private struct CardBodyButtonStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .multilineTextAlignment(.leading)
            .contentShape(Rectangle())
            .opacity(configuration.isPressed ? 0.6 : 1)
            .animation(.easeOut(duration: 0.14), value: configuration.isPressed)
    }
}

/// The card's one line of color: the mark, the state word, and the age at
/// the trailing edge. When the type is too large for one line, the age
/// moves under the state word instead of squeezing it.
private struct NeedsYouCardHeader: View {
    let signal: Signal
    let state: Text
    let project: Text?
    let age: Text?

    var body: some View {
        ViewThatFits(in: .horizontal) {
            HStack(alignment: .center, spacing: 8) {
                stateLabel
                projectLabel
                Spacer(minLength: 0)
                ageLabel
            }
            VStack(alignment: .leading, spacing: 2) {
                stateLabel
                HStack(alignment: .firstTextBaseline) {
                    projectLabel
                    Spacer(minLength: 0)
                    ageLabel
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    private var stateLabel: some View {
        HStack(alignment: .center, spacing: 7) {
            // The state word beside it says what the mark says, and more.
            StatusMark(signal)
                .accessibilityHidden(true)
            state
                .textStyle(.state)
                .foregroundStyle(signal.ink)
        }
    }

    private var ageLabel: some View {
        age?
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
    }

    private var projectLabel: some View {
        project?
            .textStyle(.caption)
            .foregroundStyle(Theme.inkSecondary)
    }
}

/// The banner that drops in when another session starts needing the person:
/// its name, and why. Tapping it opens that session.
///
/// It floats over content, so it is Liquid Glass. Place it with
/// `safeAreaInset(edge:)` or `safeAreaBar(edge:)`.
public struct AlertBanner: View {
    private let signal: Signal
    private let session: Text
    private let reason: Text
    private let action: () -> Void

    public init(_ signal: Signal = .needsYou, session: Text, reason: Text, action: @escaping () -> Void) {
        self.signal = signal
        self.session = session
        self.reason = reason
        self.action = action
    }

    public var body: some View {
        let shape = RoundedRectangle(cornerRadius: Metrics.surfaceCorner, style: .continuous)
        Button(action: action) {
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                StatusMark(signal)
                    .centeredOnRowTitle()
                VStack(alignment: .leading, spacing: 1) {
                    session
                        .textStyle(.rowTitle)
                        .foregroundStyle(Theme.ink)
                    reason
                        .textStyle(.supporting)
                        .foregroundStyle(Theme.inkSecondary)
                }
            }
            .padding(.horizontal, 16)
            .padding(.vertical, 12)
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
            .contentShape(shape)
        }
        .buttonStyle(.plain)
        .glassEffect(.regular.interactive(), in: shape)
    }
}

/// A small label in a signal's ink on its tint: a warning in the transcript.
public struct SignalChip: View {
    private let signal: Signal
    private let label: Text

    public init(_ signal: Signal, _ label: Text) {
        self.signal = signal
        self.label = label
    }

    public var body: some View {
        label
            .textStyle(.caption)
            .fontWeight(.medium)
            .foregroundStyle(signal.ink)
            .padding(.horizontal, 10)
            .padding(.vertical, 5)
            .background(signal.tint, in: Capsule())
    }
}
