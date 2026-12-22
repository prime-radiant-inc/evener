import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// The questions the session waits on, one at a time: what is asked, its
/// options as buttons, and a field for an answer in the person's own words.
/// The whole form scrolls with the transcript. Choosing an option never
/// sends the answer; only the button at the end of the card does.
///
/// Every answer in progress lives in the session's `QuestionStore`, so a
/// fold, a rotation or a trip to the Board and back changes nothing.
struct QuestionDock: View {
    let scope: SessionScope
    let answered: () -> Void

    /// The question whose own-words field is open. An open field with
    /// nothing typed is not an answer, so the store does not know about it.
    @State private var writingFor: AskQuestion.ID?

    var body: some View {
        let store = scope.questions
        if let (batch, active) = store.onShow {
            VStack(alignment: .leading, spacing: Space.s) {
                QuestionFields(
                    batch: batch,
                    question: active,
                    answer: store.answers[active.key],
                    writing: writingFor == active.key,
                    act: { act($0, on: active, in: batch) }
                )
                // Each question has its own field and focus.
                .id(active.key)
                QuestionActions(store: store, batch: batch, active: active, answered: answered)
            }
            .disabled(batch.sending)
            .padding(16)
            .dockCardSurface()
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("dock.question")
        }
    }

    private func act(_ action: QuestionAction, on question: AskQuestion, in batch: AskBatch) {
        let store = scope.questions
        switch action {
        case .choose(let option):
            writingFor = nil
            if question.multiSelect {
                var labels: [String] = []
                if case .option(let held)? = store.answers[question.key]?.resolution { labels = held }
                if let index = labels.firstIndex(of: option.label) {
                    labels.remove(at: index)
                } else {
                    labels.append(option.label)
                }
                store.setResolution(labels.isEmpty ? nil : .option(labels: labels), for: question.key)
            } else {
                // The store moves on to the next unanswered question.
                store.setResolution(.option(labels: [option.label]), for: question.key)
            }
        case .write:
            writingFor = question.key
            if case .option? = store.answers[question.key]?.resolution {
                store.setResolution(nil, for: question.key)
            }
        case .written(let text):
            let blank = text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            store.setResolution(blank ? nil : .free(text: text), for: question.key)
        case .note(let note):
            store.setNote(note, for: question.key)
        case .show(let key):
            writingFor = nil
            store.setActive(key, in: batch.id)
        }
    }
}

extension QuestionStore {
    /// Prefer a batch the person can still answer over one being sent.
    var onShow: (batch: AskBatch, question: AskQuestion)? {
        guard let batch = batches.first(where: { !$0.sending }) ?? batches.first,
            let active = batch.questions.first(where: { $0.key == activeKey[batch.id] }) ?? batch.questions.first
        else { return nil }
        return (batch, active)
    }
}

private enum QuestionAction {
    case choose(AskOption)
    /// Open the field for an answer in the person's own words.
    case write
    case written(String)
    case note(String)
    /// Show another question of the batch.
    case show(key: AskQuestion.ID)
}

/// Show the next unanswered question or send the completed batch.
private struct QuestionActions: View {
    let store: QuestionStore
    let batch: AskBatch
    let active: AskQuestion
    /// The person's answers were written to be sent.
    let answered: () -> Void

    /// The last send was not written.
    @State private var sendFailed = false

    var body: some View {
        let unanswered = batch.questions.filter { store.answers[$0.key]?.resolution == nil }.map(\.key)
        VStack(alignment: .leading, spacing: 8) {
            if sendFailed {
                // The store does not say why, so neither does this.
                Text(
                    "Couldn't send your answer",
                    comment: "On a question: the answers could not be sent. The person's choices stay, to send again.")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
            }
            QuestionPrimaryButton(
                next: Self.nextToAnswer(
                    after: active, in: batch, answered: store.answers[active.key]?.resolution != nil,
                    unanswered: unanswered),
                canSend: store.reply(for: batch.id) != nil && unanswered.isEmpty,
                count: batch.questions.count,
                show: { store.setActive($0, in: batch.id) },
                send: send)
        }
        .onChange(of: batch.id) { sendFailed = false }
    }

    private func send() {
        sendFailed = false
        switch store.send(batch.id) {
        case .sent: answered()
        case .failed: sendFailed = true
        case .notReady, .stale: break
        }
    }

    /// The next question with no answer, once the one on show has one:
    /// where the primary button goes before it can send.
    private static func nextToAnswer(
        after question: AskQuestion, in batch: AskBatch, answered: Bool, unanswered: [AskQuestion.ID]
    ) -> AskQuestion.ID? {
        guard answered, !unanswered.isEmpty else { return nil }
        let keys = batch.questions.map(\.key)
        let index = keys.firstIndex(of: question.key) ?? 0
        let after = keys.suffix(from: index + 1).first { unanswered.contains($0) }
        return after ?? unanswered.first
    }
}

private struct QuestionFields: View {
    let batch: AskBatch
    let question: AskQuestion
    let answer: AskAnswer?
    let writing: Bool
    let act: (QuestionAction) -> Void

    /// Whether the person is typing an answer in their own words.
    @FocusState private var writingFocused: Bool

    private var index: Int { batch.questions.firstIndex { $0.key == question.key } ?? 0 }
    private var count: Int { batch.questions.count }

    var body: some View {
        VStack(alignment: .leading, spacing: Space.s) {
            DockCardHeader(
                signal: .needsYou, state: Text("Question", comment: "State word: the session waits on a question.")
            ) {
                if count > 1 {
                    QuestionStepper(
                        index: index, count: count,
                        show: { act(.show(key: batch.questions[$0].key)) })
                }
            }
            // The stepper's targets reach further below the header than the
            // gap to the question's text, and must take the touch there.
            .zIndex(1)
            QuestionText(question: question)
            VStack(spacing: Space.s) {
                ForEach(Array(question.options.enumerated()), id: \.offset) { offset, option in
                    QuestionOptionButton(
                        option: option, multiSelect: question.multiSelect, selected: isSelected(option),
                        choose: { act(.choose(option)) }
                    )
                    .accessibilityIdentifier("dock.question.option.\(offset)")
                }
                OwnWordsAnswer(
                    text: freeText, open: writing || freeText != nil, focused: $writingFocused,
                    write: { act(.write) }, written: { act(.written($0)) })
                if case .option? = answer?.resolution {
                    TextField("Add a note (optional)", text: Binding(
                        get: { answer?.note ?? "" }, set: { act(.note($0)) }), axis: .vertical)
                        .questionField()
                        .accessibilityIdentifier("dock.question.note")
                }
            }
        }
    }

    private func isSelected(_ option: AskOption) -> Bool {
        if case .option(let labels)? = answer?.resolution { return labels.contains(option.label) }
        return false
    }

    private var freeText: String? {
        if case .free(let text)? = answer?.resolution { return text }
        return nil
    }
}

/// The question itself: its heading, what it asks, and why.
private struct QuestionText: View {
    let question: AskQuestion

    var body: some View {
        VStack(alignment: .leading, spacing: Space.s) {
            if !question.header.isEmpty {
                Text(verbatim: question.header)
                    .textStyle(.caption)
                    .fontWeight(.semibold)
                    .foregroundStyle(Theme.inkSecondary)
            }
            QuestionProse(question: question.question, why: question.why, fallback: question.ifUnanswered)
            if question.multiSelect {
                Text("Choose any that apply", comment: "Under a question that takes more than one option.")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("dock.question.text")
    }
}

/// The agent's question, its reason, and its stated fallback, as recorded.
struct QuestionProse: View {
    let question: String
    let why: String?
    let fallback: String?

    @State private var content = MarkdownContent()

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            MarkdownView(content, compactHeadings: true)
                .task(id: question) { await content.update(question, isStreaming: false).value }
            if let why, !why.isEmpty {
                SessionMarkdownText(why, style: .supporting)
            }
            if let fallback, !fallback.isEmpty {
                Text("If unanswered").textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                SessionMarkdownText(fallback, style: .supporting)
            }
        }
    }
}

/// Which question of several this is, with a step to the one before and
/// the one after.
private struct QuestionStepper: View {
    let index: Int
    let count: Int
    let show: (Int) -> Void

    var body: some View {
        HStack(spacing: 0) {
            step(
                to: index - 1, systemImage: "chevron.left",
                title: Text("Previous question", comment: "Button that shows the question before this one."),
                identifier: "dock.question.previous")
            Text("\(index + 1) of \(count)", comment: "Which question this is, of how many.")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityIdentifier("dock.question.count")
            step(
                to: index + 1, systemImage: "chevron.right",
                title: Text("Next question", comment: "Button that shows the question after this one."),
                identifier: "dock.question.next")
        }
        // The steps reach above and below the line they sit on, so the
        // header keeps its height.
        .padding(.vertical, -12)
        .padding(.trailing, -12)
    }

    private func step(to target: Int, systemImage: String, title: Text, identifier: String) -> some View {
        Button {
            show(target)
        } label: {
            Label {
                title
            } icon: {
                Image(systemName: systemImage)
            }
            .labelStyle(.iconOnly)
            .font(.system(.footnote, design: .default, weight: .semibold))
            .foregroundStyle(Theme.ink)
            .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(!(0..<count).contains(target))
        .opacity((0..<count).contains(target) ? 1 : 0.3)
        .accessibilityIdentifier(identifier)
    }
}

private struct QuestionOptionButton: View {
    let option: AskOption
    let multiSelect: Bool
    let selected: Bool
    let choose: () -> Void

    var body: some View {
        Button(action: choose) {
            HStack(alignment: .firstTextBaseline, spacing: Space.m) {
                OptionMark(multiSelect: multiSelect, selected: selected)
                VStack(alignment: .leading, spacing: 2) {
                    Text(verbatim: option.label)
                    if !option.detail.isEmpty {
                        Text(verbatim: option.detail)
                            .textStyle(.supporting)
                            .foregroundStyle(Theme.inkSecondary)
                    }
                    if option.recommended {
                        Text("Recommended", comment: "Marks the option the agent recommends.")
                            .textStyle(.caption)
                            .foregroundStyle(Theme.inkTertiary)
                    }
                }
            }
        }
        .buttonStyle(.option)
        .accessibilityAddTraits(selected ? .isSelected : [])
    }
}

/// Whether an option is chosen: a radio for one answer, a square for several.
/// It grows with the option's words.
private struct OptionMark: View {
    let multiSelect: Bool
    let selected: Bool

    @ScaledMetric(relativeTo: .body) private var scaledSide: CGFloat = 20
    @Environment(\.readingTextScale) private var readingScale

    var body: some View {
        let side = scaledSide * readingScale
        // The radio's measures are for a side of 20.
        let point = side / 20
        Group {
            if multiSelect {
                Image(systemName: selected ? "checkmark.square.fill" : "square")
                    .resizable()
                    .scaledToFit()
                    .foregroundStyle(selected ? Theme.accent : Theme.inkSecondary)
            } else if selected {
                Circle()
                    .fill(Theme.accent)
                    .overlay { Circle().fill(Theme.onAccent).padding(5 * point) }
            } else {
                Circle().strokeBorder(Theme.inkSecondary, lineWidth: 1.5 * point)
            }
        }
        .frame(width: side, height: side)
        // Centered on the capitals of the first line of the words beside it.
        .alignmentGuide(.firstTextBaseline) { $0[VerticalAlignment.center] + 6 * point }
        .accessibilityHidden(true)
    }
}

/// "Something else…": a button until the person wants to answer in their
/// own words, then the field they type the answer into.
private struct OwnWordsAnswer: View {
    /// The typed answer; nil when the question has none.
    let text: String?
    let open: Bool
    var focused: FocusState<Bool>.Binding
    let write: () -> Void
    let written: (String) -> Void

    var body: some View {
        if open {
            TextField(
                text: Binding(get: { text ?? "" }, set: { if $0 != (text ?? "") { written($0) } }), axis: .vertical
            ) {
                Text("Your answer", comment: "Placeholder of the field for answering a question in your own words.")
            }
            .lineLimit(1...4)
            .textStyle(.message)
            .foregroundStyle(Theme.ink)
            .focused(focused)
            .questionField()
            .accessibilityIdentifier("dock.question.otherField")
            // The person asked for the field, so it takes the keyboard. A
            // field restored with its text waits to be tapped.
            .onAppear { if text == nil { focused.wrappedValue = true } }
        } else {
            Button(action: write) {
                Text("Something else…", comment: "Button that lets the person answer a question in their own words.")
            }
            .buttonStyle(.option)
            .accessibilityIdentifier("dock.question.other")
        }
    }
}

private extension View {
    func questionField() -> some View {
        let shape = RoundedRectangle(cornerRadius: Radius.block, style: .continuous)
        return textFieldStyle(.plain)
            .padding(.horizontal, Space.m)
            .padding(.vertical, 11)
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
            .overlay { shape.strokeBorder(Theme.edge, lineWidth: 1).allowsHitTesting(false) }
    }
}

/// Send, once every question has an answer; before that, on to the next
/// question that needs one.
private struct QuestionPrimaryButton: View {
    /// The next question to answer, when this one is answered and others
    /// are not.
    let next: AskQuestion.ID?
    let canSend: Bool
    let count: Int
    let show: (AskQuestion.ID) -> Void
    let send: () -> Void

    var body: some View {
        HStack {
            Spacer(minLength: 0)
            if let next, !canSend {
                Button {
                    show(next)
                } label: {
                    Text("Next question", comment: "Button that moves to the next question that still needs an answer.")
                }
                .buttonStyle(.ink)
                .accessibilityIdentifier("dock.question.continue")
            } else {
                Button {
                    send()
                } label: {
                    count > 1
                        ? Text("Send answers", comment: "Button that sends the answers to several questions.")
                        : Text("Send answer", comment: "Button that sends the answer to a question.")
                }
                .buttonStyle(.ink)
                .disabled(!canSend)
                .accessibilityHint(canSend ? Text(verbatim: "") : unansweredHint)
                .accessibilityIdentifier("dock.question.send")
            }
        }
    }

    private var unansweredHint: Text {
        count > 1
            ? Text("Answer each question first", comment: "VoiceOver hint on Send answers while a question has no answer.")
            : Text("Choose an answer first", comment: "VoiceOver hint on Send answer while nothing is chosen.")
    }
}
