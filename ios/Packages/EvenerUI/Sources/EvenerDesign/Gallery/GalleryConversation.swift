#if DEBUG
import EvenerMarkdown
import SwiftUI

/// A mock stretch of conversation: the person's message, quiet machinery,
/// an agent's reply set for reading, and a reply still streaming, over the
/// glass composer.
struct GalleryConversation: View {
    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 22) {
                PersonBubbleSample(text: "Port the transcript reducer from the TypeScript client and run it against the recorded fixtures.")
                MachinerySample()
                ReplySample()
                NoticeSample()
                StreamingReplySample()
            }
            .padding(.horizontal, Metrics.pageMargin)
            .padding(.vertical, 16)
        }
        .defaultScrollAnchor(.bottom)
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .safeAreaBar(edge: .bottom) {
            ComposerSample()
        }
        // The composer is two rows of glass. Under the soft edge the prose
        // passing beneath stays legible enough to fight the placeholder, so
        // the transcript ends at a hard edge above it.
        .scrollEdgeEffectStyle(.hard, for: .bottom)
        .navigationTitle(Text(verbatim: "Port the transcript reducer"))
        .navigationSubtitle(Text(verbatim: "Working · 2 agents · 3m"))
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItemGroup(placement: .topBarTrailing) {
                Button {} label: {
                    Label {
                        Text(verbatim: "Overview")
                    } icon: {
                        Image(systemName: "list.bullet.rectangle")
                    }
                }
                Button {} label: {
                    Label {
                        Text(verbatim: "Find")
                    } icon: {
                        Image(systemName: "magnifyingglass")
                    }
                }
                Button {} label: {
                    Label {
                        Text(verbatim: "More")
                    } icon: {
                        Image(systemName: "ellipsis")
                    }
                }
            }
        }
    }
}

/// Thinking and tool calls, folded to one quiet line each.
private struct MachinerySample: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 9) {
            MachineryLine(symbol: "sparkle", intent: "Thought", target: "12s")
            MachineryLine(symbol: "doc.text", intent: "Read the TypeScript reducer", target: "reducer.ts")
            MachineryLine(symbol: "magnifyingglass", intent: "Found where deltas are applied", target: "applyItemDelta")
            MachineryLine(symbol: "pencil", intent: "Wrote the Swift port", target: "ThreadReducer.swift")
            MachineryLine(symbol: "terminal", intent: "Ran the fixtures", target: "swift test")
        }
    }
}

private struct MachineryLine: View {
    let symbol: String
    let intent: String
    let target: String

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Image(systemName: symbol)
                .font(.system(.footnote, design: .default, weight: .regular))
                .foregroundStyle(Theme.inkTertiary)
                .frame(width: 18)
            Text(verbatim: intent)
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
            Text(verbatim: target)
                .textStyle(.code)
                .foregroundStyle(Theme.inkTertiary)
                .lineLimit(1)
                .truncationMode(.middle)
        }
    }
}

/// A finished reply: prose in New York, a code block, and a diff.
private struct ReplySample: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text(verbatim: "Ported, with two fixtures failing")
                .textStyle(.sectionTitle)
                .foregroundStyle(Theme.ink)
            Text("The reducer is ported and I ran it against all 41 recorded fixtures. 39 pass. The two that fail both replay a turn that was cut off mid-stream, and they fail the same way: \(Text(verbatim: "apply(_:)").font(.system(.callout, design: .monospaced, weight: .regular))) returns early, so the partial reply is never kept.")
                .textStyle(.prose)
                .foregroundStyle(Theme.ink)
            CodeBlockView(code: Self.code, language: "swift")
            Text(verbatim: "The web client drops a partial reply on purpose. On a phone I think keeping it is right, because the person may have read half of it before the connection dropped.")
                .textStyle(.prose)
                .foregroundStyle(Theme.ink)
            DiffView(Self.diff)
        }
    }

    private static let code = """
    mutating func apply(_ delta: ItemDelta) {
        guard turn.isComplete else { return }
        guard let index = items.firstIndex(where: { $0.id == delta.itemID }) else { return }
        items[index].text += delta.text
    }
    """

    private static let diff = UnifiedDiff(parsing: """
    --- a/Sources/EvenerCore/ThreadReducer.swift
    +++ b/Sources/EvenerCore/ThreadReducer.swift
    @@ -41,4 +41,4 @@ mutating func apply(_ delta: ItemDelta)
     func apply(_ delta: ItemDelta) {
    -  guard turn.isDone else { return }
    +  guard turn.isOpen else { return }
       items[index].text += delta.text
    """)
}

/// A system notice and a warning: a small caption, then the amber dot and
/// its words.
private struct NoticeSample: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Text(verbatim: "Context compacted · 2:14 PM")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
            HStack(spacing: Space.s) {
                StatusMark(.needsYou)
                Text(verbatim: "Rate limited · retrying in 8s")
                    .textStyle(.row)
                    .foregroundStyle(Signal.needsYou.ink)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

private struct StreamingReplySample: View {
    var body: some View {
        Text(verbatim: "Both failures come from the same guard. I'm changing it so a turn that was cut off keeps what it had, then running the suite again to make sure the other 39 still")
            .textStyle(.prose)
            .foregroundStyle(Theme.ink)
            .streamingCaret()
    }
}

/// The liveness line and the composer, as they float over the transcript.
/// Both are glass, so the words in them stay legible over the prose that
/// scrolls beneath.
private struct ComposerSample: View {
    @State private var draft = ""

    var body: some View {
        GlassEffectContainer(spacing: 8) {
            VStack(alignment: .leading, spacing: 8) {
                HStack(alignment: .center, spacing: 8) {
                    StatusMark(.working)
                    Text(verbatim: "Working · running the fixture suite")
                        .textStyle(.supporting)
                        .foregroundStyle(Theme.ink)
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 7)
                .glassEffect(.regular, in: RoundedRectangle(cornerRadius: 17, style: .continuous))
                ComposerCapsule {
                    Button("Add", systemImage: "plus") {}
                } field: {
                    TextField(text: $draft, axis: .vertical) {
                        Text(verbatim: "Message")
                    }
                    .lineLimit(1...6)
                } action: {
                    InkIconButton("Stop", systemImage: "stop.fill") {}
                }
            }
        }
        .padding(.horizontal, 12)
        .padding(.bottom, 8)
    }
}
#endif
