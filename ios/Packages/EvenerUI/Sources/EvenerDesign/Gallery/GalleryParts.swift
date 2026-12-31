#if DEBUG
import SwiftUI

/// Each part of the module on its own, and the palette's measured contrast.
struct GalleryParts: View {
    /// The part the page opens on.
    let openingPart: DesignGallery.Part

    @State private var position = ScrollPosition(idType: DesignGallery.Part.self)

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 36) {
                ForEach(DesignGallery.Part.allCases, id: \.self) { part in
                    PartsSection(part: part)
                }
            }
            .scrollTargetLayout()
            .padding(.horizontal, Metrics.pageMargin)
            .padding(.vertical, 16)
        }
        .scrollPosition($position)
        .onAppear {
            position.scrollTo(id: openingPart, anchor: .top)
        }
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .navigationTitle(Text(verbatim: "Parts"))
        .toolbarTitleDisplayMode(.inline)
    }
}

private struct PartsSection: View {
    let part: DesignGallery.Part

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            VStack(alignment: .leading, spacing: 8) {
                Text(verbatim: part.title)
                    .textStyle(.sectionTitle)
                    .foregroundStyle(Theme.ink)
                Hairline()
            }
            switch part {
            case .marks: MarksPart()
            case .pulse: PulsePart()
            case .caret: CaretPart()
            case .type: TypePart()
            case .buttons: ButtonsPart()
            case .composer: ComposerPart()
            case .cards: CardsPart()
            case .banner: BannerPart()
            case .haptics: HapticsPart()
            case .color: ColorPart()
            case .contrast: ContrastPart()
            }
        }
    }
}

private extension DesignGallery.Part {
    var title: String {
        switch self {
        case .marks: "Status marks"
        case .pulse: "Pulse trace"
        case .caret: "Streaming caret"
        case .type: "Type"
        case .buttons: "Buttons"
        case .composer: "Composer"
        case .cards: "Needs-you card"
        case .banner: "Banner"
        case .haptics: "Haptics"
        case .color: "Color"
        case .contrast: "Contrast"
        }
    }
}

private struct PartLabel: View {
    let text: String

    var body: some View {
        Text(verbatim: text)
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
    }
}

// MARK: Marks

private struct MarksPart: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            MarkSpecimen(name: "Needs you") { StatusMark(.needsYou) }
            MarkSpecimen(name: "Working") { StatusMark(.working) }
            MarkSpecimen(name: "Warning") { StatusMark(.warning) }
            MarkSpecimen(name: "Success") { StatusMark(.success) }
            MarkSpecimen(name: "Failed") { StatusMark(.failed) }
            MarkSpecimen(name: "Unread") { UnreadDot() }
            MarkSpecimen(name: "Idle has no mark") { EmptyView() }
        }
    }
}

private struct MarkSpecimen<Mark: View>: View {
    let name: String
    @ViewBuilder let mark: Mark

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 12) {
            ZStack {
                Color.clear.frame(width: 20, height: 0)
                mark
            }
            .centeredOnRowTitle()
            Text(verbatim: name)
                .textStyle(.rowTitle)
                .foregroundStyle(Theme.ink)
        }
    }
}

// MARK: Pulse

private struct PulsePart: View {
    @State private var live = SampleLevels.steady
    @State private var step = 0

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            PulseSpecimen(name: "Busy", levels: SampleLevels.busy)
            PulseSpecimen(name: "Steady", levels: SampleLevels.steady)
            PulseSpecimen(name: "Just started", levels: SampleLevels.justStarted)
            PulseSpecimen(name: "Gone quiet", levels: SampleLevels.goneQuiet)
            PulseSpecimen(name: "Flat", levels: SampleLevels.flat)
            PulseSpecimen(name: "A denser window", levels: SampleLevels.minute)
            AdaptiveRow(alignment: .firstTextBaseline, spacing: 12) {
                Button {
                    advance()
                } label: {
                    Text(verbatim: "Next sample")
                }
                .buttonStyle(.quiet)
                .frame(maxWidth: .infinity, alignment: .leading)
                PulseTrace(levels: live)
            }
            PartLabel(text: "The trace moves only when its levels change.")
        }
    }

    private func advance() {
        step += 1
        let next = SampleLevels.minute[step % SampleLevels.minute.count]
        live = Array(live.dropFirst()) + [next]
    }
}

private struct PulseSpecimen: View {
    let name: String
    let levels: [Double]

    var body: some View {
        AdaptiveRow(alignment: .firstTextBaseline, spacing: 12) {
            Text(verbatim: name)
                .textStyle(.rowTitle)
                .foregroundStyle(Theme.ink)
                .frame(maxWidth: .infinity, alignment: .leading)
            PulseTrace(levels: levels)
        }
    }
}

// MARK: Caret

private struct CaretPart: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text(verbatim: "The suite is running again, and so far every fixture that passed before still")
                .textStyle(.prose)
                .foregroundStyle(Theme.ink)
                .streamingCaret()
            Text(verbatim: "git status --short")
                .textStyle(.code)
                .foregroundStyle(Theme.ink)
                .streamingCaret()
        }
    }
}

// MARK: Type

private struct TypePart: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 18) {
            TypeSpecimen(name: "Large title · SF", style: .largeTitle, sample: "Workbench")
            TypeSpecimen(name: "Section title · SF", style: .sectionTitle, sample: "Needs you")
            TypeSpecimen(
                name: "Prose · SF",
                style: .prose,
                sample: "The reducer is ported and I ran it against all 41 recorded fixtures. The two that fail both replay a turn that was cut off mid-stream."
            )
            TypeSpecimen(
                name: "Message · SF",
                style: .message,
                sample: "Port the transcript reducer and run it against the recorded fixtures."
            )
            TypeSpecimen(name: "Row title · SF", style: .rowTitle, sample: "Port the transcript reducer")
            TypeSpecimen(name: "Supporting · SF", style: .supporting, sample: "Running the fixture suite", ink: Theme.inkSecondary)
            TypeSpecimen(name: "State · SF", style: .state, sample: "Question", ink: Signal.needsYou.ink)
            TypeSpecimen(name: "Caption · SF", style: .caption, sample: "evener · 2 agents · 3m", ink: Theme.inkTertiary)
            TypeSpecimen(name: "Group label · SF", style: .groupLabel, sample: "Workspace", ink: Theme.inkSecondary)
            TypeSpecimen(name: "Control · SF", style: .control, sample: "Send answers")
            TypeSpecimen(
                name: "Code · SF Mono",
                style: .code,
                sample: "guard turn.isComplete else { return }\nitems[index].text += delta.text"
            )
        }
    }
}

private struct TypeSpecimen: View {
    let name: String
    let style: TextStyle
    let sample: String
    var ink: Color = Theme.ink

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            PartLabel(text: name)
            Text(verbatim: sample)
                .textStyle(style)
                .foregroundStyle(ink)
        }
    }
}

// MARK: Controls

private struct ButtonsPart: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            AdaptiveRow {
                Button {} label: { Text(verbatim: "Allow") }
                    .buttonStyle(.ink)
                Button {} label: { Text(verbatim: "Deny") }
                    .buttonStyle(.quiet)
                Button {} label: { Text(verbatim: "Start") }
                    .buttonStyle(.ink)
                    .disabled(true)
            }
            VStack(spacing: 8) {
                Button {} label: { Text(verbatim: "Keep the partial reply") }
                Button {} label: { Text(verbatim: "An answer long enough that it has to wrap onto a second line of the option") }
            }
            .buttonStyle(.option)
            HStack(spacing: 12) {
                GlassIconButton("Add", systemImage: "plus") {}
                GlassIconButton("Jump to latest", systemImage: "arrow.down") {}
                InkIconButton("Send", systemImage: "paperplane.fill") {}
                Button("Stop", systemImage: "octagon.fill") {}
                    .labelStyle(.iconOnly)
                    .font(.title2)
                    .foregroundStyle(Signal.failed.ink)
                    .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                    .buttonStyle(.plain)
                InkIconButton("Send", systemImage: "paperplane.fill") {}
                    .disabled(true)
            }
        }
    }
}

private struct ComposerPart: View {
    @State private var empty = ""
    @State private var draft = "Keep the partial reply, and add a fixture for a turn that is cut off before its first item."

    var body: some View {
        VStack(spacing: 12) {
            ComposerCapsule {
                Button("Add", systemImage: "plus") {}
            } field: {
                TextField(text: $empty, axis: .vertical) {
                    Text(verbatim: "Message")
                }
            } action: {
                InkIconButton("Send", systemImage: "paperplane.fill") {}
                    .disabled(true)
            }
            ComposerCapsule {
                Button("Add", systemImage: "plus") {}
            } field: {
                TextField(text: $draft, axis: .vertical) {
                    Text(verbatim: "Message")
                }
                .lineLimit(1...6)
            } action: {
                InkIconButton("Send", systemImage: "paperplane.fill") {}
            }
        }
    }
}

private struct CardsPart: View {
    var body: some View {
        VStack(spacing: 12) {
            QuestionCardSample()
            ApprovalCardSample()
            FailedCardSample()
        }
    }
}

private struct BannerPart: View {
    var body: some View {
        VStack(spacing: 12) {
            AlertBanner(
                session: Text(verbatim: "Draft the 0.4 release notes"),
                reason: Text(verbatim: "Asks which changes to leave out")
            ) {}
            AlertBanner(
                .failed,
                session: Text(verbatim: "Bisect the flaky drain test"),
                reason: Text(verbatim: "Failed · the provider was overloaded")
            ) {}
        }
    }
}

private struct HapticsPart: View {
    @State private var resolved = 0
    @State private var needed = 0

    var body: some View {
        AdaptiveRow {
            Button {
                resolved += 1
            } label: {
                Text(verbatim: "Card resolved")
            }
            .haptic(.cardResolved, trigger: resolved)
            Button {
                needed += 1
            } label: {
                Text(verbatim: "Needs you")
            }
            .haptic(.needsYou, trigger: needed)
        }
        .buttonStyle(.quiet)
    }
}

// MARK: Color

private struct ColorPart: View {
    private static let columns = [GridItem(.adaptive(minimum: 96), spacing: 10, alignment: .top)]

    var body: some View {
        VStack(alignment: .leading, spacing: 18) {
            LazyVGrid(columns: Self.columns, alignment: .leading, spacing: 12) {
                Swatch(name: "Paper", color: Theme.paper)
                Swatch(name: "Raised", color: Theme.raised)
                Swatch(name: "Inset", color: Theme.inset)
                Swatch(name: "Ink", color: Theme.ink)
                Swatch(name: "Ink secondary", color: Theme.inkSecondary)
                Swatch(name: "Ink tertiary", color: Theme.inkTertiary)
                Swatch(name: "Hairline", color: Theme.hairline)
                Swatch(name: "Edge", color: Theme.edge)
                Swatch(name: "Wash", color: Theme.wash)
                Swatch(name: "Action", color: Theme.accent)
                Swatch(name: "Action ink", color: Theme.accentInk)
                Swatch(name: "Diff added", color: Theme.diffAdded)
                Swatch(name: "Diff removed", color: Theme.diffRemoved)
            }
            ForEach(Signal.allCases, id: \.self) { signal in
                LazyVGrid(columns: Self.columns, alignment: .leading, spacing: 12) {
                    Swatch(name: "\(signal.galleryName) mark", color: signal.mark)
                    Swatch(name: "\(signal.galleryName) ink", color: signal.ink)
                    Swatch(name: "\(signal.galleryName) tint", color: signal.tint)
                }
            }
        }
    }
}

private struct Swatch: View {
    let name: String
    let color: Color

    var body: some View {
        let shape = RoundedRectangle(cornerRadius: Radius.block, style: .continuous)
        VStack(alignment: .leading, spacing: 6) {
            shape
                .fill(color)
                .frame(height: 52)
                .overlay { shape.strokeBorder(Theme.hairline, lineWidth: 1) }
            PartLabel(text: name)
        }
    }
}

private extension Signal {
    var galleryName: String {
        switch self {
        case .needsYou: "Needs you"
        case .working: "Working"
        case .warning: "Warning"
        case .success: "Success"
        case .failed: "Failed"
        }
    }
}

// MARK: Contrast

/// The palette's pairings, measured from the colors as they resolve in the
/// current appearance. Text needs 4.5:1 (WCAG AA); a mark needs 3:1.
private struct ContrastPart: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            ContrastRow(name: "Ink on paper", foreground: Theme.ink, background: Theme.paper)
            ContrastRow(name: "Ink on raised", foreground: Theme.ink, background: Theme.raised)
            ContrastRow(name: "Ink on inset", foreground: Theme.ink, background: Theme.inset)
            ContrastRow(name: "Secondary on paper", foreground: Theme.inkSecondary, background: Theme.paper)
            ContrastRow(name: "Secondary on raised", foreground: Theme.inkSecondary, background: Theme.raised)
            ContrastRow(name: "Secondary on inset", foreground: Theme.inkSecondary, background: Theme.inset)
            ContrastRow(name: "Tertiary on paper", foreground: Theme.inkTertiary, background: Theme.paper)
            ContrastRow(name: "Tertiary on raised", foreground: Theme.inkTertiary, background: Theme.raised)
            ContrastRow(name: "Tertiary on inset", foreground: Theme.inkTertiary, background: Theme.inset)
            ContrastRow(name: "Paper on ink", foreground: Theme.onInk, background: Theme.ink)
            ContrastRow(name: "Primary action", foreground: Theme.onAccent, background: Theme.accent)
            ContrastRow(name: "Fixed fill", foreground: Theme.onFill, background: Theme.accentFill)
            ContrastRow(name: "Delivered message", foreground: Theme.ink, background: Theme.accentTint)
            ContrastRow(name: "Link in a message", foreground: Theme.accentInk, background: Theme.accentTint)
            ContrastRow(name: "Link on paper", foreground: Theme.accentInk, background: Theme.paper)
            ContrastRow(name: "Link on inset", foreground: Theme.accentInk, background: Theme.inset)
            ContrastRow(name: "Found text", foreground: Theme.ink, background: Theme.selection)
            ContrastRow(name: "Metadata on wash", foreground: Theme.inkTertiary, background: Theme.wash)
            ContrastRow(name: "Working mark on wash", foreground: Signal.working.mark, background: Theme.wash, minimum: 3)
            ContrastRow(name: "Destructive swipe action", foreground: Theme.onFill, background: Theme.destructiveAction)
            ContrastRow(name: "Ink on diff added", foreground: Theme.ink, background: Theme.diffAdded)
            ContrastRow(name: "Ink on diff removed", foreground: Theme.ink, background: Theme.diffRemoved)
            ForEach(Signal.allCases, id: \.self) { signal in
                ContrastRow(name: "\(signal.galleryName) ink on its tint", foreground: signal.ink, background: signal.tint)
                ContrastRow(name: "\(signal.galleryName) ink on paper", foreground: signal.ink, background: Theme.paper)
                ContrastRow(name: "\(signal.galleryName) ink on raised", foreground: signal.ink, background: Theme.raised)
                ContrastRow(name: "\(signal.galleryName) mark on paper", foreground: signal.mark, background: Theme.paper, minimum: 3)
                ContrastRow(name: "\(signal.galleryName) mark on raised", foreground: signal.mark, background: Theme.raised, minimum: 3)
            }
        }
    }
}

struct ContrastRow: View {
    let name: String
    let foreground: Color
    let background: Color
    var minimum: Double = 4.5

    @Environment(\.self) private var environment

    var body: some View {
        let ratio = Self.ratio(foreground.resolve(in: environment), background.resolve(in: environment))
        AdaptiveRow(alignment: .firstTextBaseline) {
            Text(verbatim: "Aa")
                .textStyle(.rowTitle)
                .foregroundStyle(foreground)
                .padding(.horizontal, 10)
                .padding(.vertical, 4)
                .background(background, in: RoundedRectangle(cornerRadius: Radius.chip, style: .continuous))
                .overlay { RoundedRectangle(cornerRadius: Radius.chip, style: .continuous).strokeBorder(Theme.hairline, lineWidth: 1) }
            Text(verbatim: name)
                .textStyle(.supporting)
                .foregroundStyle(Theme.ink)
                .frame(maxWidth: .infinity, alignment: .leading)
            Text(verbatim: "\(ratio.formatted(.number.precision(.fractionLength(2)))) : 1")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
            Text(verbatim: ratio >= minimum ? "passes" : "FAILS")
                .textStyle(.caption)
                .fontWeight(ratio >= minimum ? .regular : .bold)
                .foregroundStyle(Theme.ink)
        }
    }

    /// The WCAG 2 contrast ratio of two opaque colors.
    static func ratio(_ first: Color.Resolved, _ second: Color.Resolved) -> Double {
        let lighter = max(luminance(first), luminance(second))
        let darker = min(luminance(first), luminance(second))
        return (lighter + 0.05) / (darker + 0.05)
    }

    /// WCAG 2 relative luminance. `Color.Resolved` already holds linear
    /// components, so the sRGB transfer function is not repeated here.
    private static func luminance(_ color: Color.Resolved) -> Double {
        0.2126 * Double(color.linearRed) + 0.7152 * Double(color.linearGreen) + 0.0722 * Double(color.linearBlue)
    }
}
#endif
