import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// The questions the session waits on, one at a time: what is asked, its
/// options as buttons, and a field for an answer in the person's own words.
/// Choosing only chooses; `QuestionDockActions`, which the dock keeps in
/// sight below the part that scrolls, sends.
///
/// Every answer in progress lives in the session's `QuestionStore`, so a
/// fold, a rotation or a trip to the Board and back changes nothing.
struct QuestionDock: View {
    let scope: SessionScope

    /// The question whose own-words field is open. An open field with
    /// nothing typed is not an answer, so the store does not know about it.
    @State private var writingFor: AskQuestion.ID?

    var body: some View {
        let store = scope.questions
        if let (batch, active) = store.onShow {
            QuestionCard(
                batch: batch,
                question: active,
                answer: store.answers[active.key],
                writing: writingFor == active.key,
                act: { act($0, on: active, in: batch) }
            )
            // One question's card is not the next one's: the field, its
            // focus and the scroll position start over.
            .id(active.key)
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
    /// The batch the dock shows and its question on show. A batch being
    /// sent is frozen and about to leave; the next one that can still be
    /// answered takes the dock.
    fileprivate var onShow: (batch: AskBatch, question: AskQuestion)? {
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

/// Send for the question on show, or the way on to the next question that
/// still needs an answer. The dock keeps it out of the part that scrolls,
/// so it is in sight whatever the room and however long the options run.
struct QuestionDockActions: View {
    let scope: SessionScope
    /// The person's answers were written to be sent.
    let answered: () -> Void

    /// The last send was not written.
    @State private var sendFailed = false

    var body: some View {
        let store = scope.questions
        if let (batch, active) = store.onShow {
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
                    send: { send(batch) })
            }
            // Answers on their way are not sent again.
            .disabled(batch.sending)
            .dockDecisionSurface()
            .onChange(of: batch.id) { sendFailed = false }
        }
    }

    private func send(_ batch: AskBatch) {
        sendFailed = false
        switch scope.questions.send(batch.id) {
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

private struct QuestionCard: View {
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
        VStack(alignment: .leading, spacing: 12) {
            DockCardHeader(
                signal: .needsYou, state: Text("Question", comment: "State word: the session waits on a question.")
            ) {
                if count > 1 {
                    QuestionStepper(
                        index: index, count: count,
                        show: { act(.show(key: batch.questions[$0].key)) })
                }
            }
            QuestionText(question: question)
            VStack(spacing: 8) {
                ForEach(Array(question.options.enumerated()), id: \.offset) { offset, option in
                    QuestionOptionButton(
                        option: option, multiSelect: question.multiSelect, selected: isSelected(option),
                        choose: { act(.choose(option)) }
                    )
                    .accessibilityIdentifier("dock.question.option.\(offset)")
                }
                if case .option? = answer?.resolution {
                    TextField("Add a note (optional)", text: Binding(
                        get: { answer?.note ?? "" }, set: { act(.note($0)) }), axis: .vertical)
                        .questionField()
                        .accessibilityIdentifier("dock.question.note")
                }
                OwnWordsAnswer(
                    text: freeText, open: writing || freeText != nil, focused: $writingFocused,
                    write: { act(.write) }, written: { act(.written($0)) })
                    // While the person types their own answer, the field
                    // stays above the keyboard, which shrinks the room the
                    // dock scrolls in.
                    .keptInDockSight("dock.question.ownWords", while: writingFocused)
            }
        }
        // Answers on their way are not edited.
        .disabled(batch.sending)
        .padding(16)
        .dockCardSurface(.details)
        // The question starts in sight, whatever else the dock holds above
        // it, until the person types an answer, which then is kept in sight.
        .keptInDockSight("dock.question.card", while: !writingFocused, anchor: .top)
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
        VStack(alignment: .leading, spacing: 6) {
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
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                // A filled mark for a chosen answer and an open one
                // otherwise; round for one answer, square for several.
                Image(systemName: symbol)
                    .foregroundStyle(selected ? Theme.accentInk : Theme.inkTertiary)
                    .accessibilityHidden(true)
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

    private var symbol: String {
        switch (multiSelect, selected) {
        case (false, false): "circle"
        case (false, true): "checkmark.circle.fill"
        case (true, false): "square"
        case (true, true): "checkmark.square.fill"
        }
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
        let shape = RoundedRectangle(cornerRadius: 14, style: .continuous)
        return textFieldStyle(.plain)
            .padding(.horizontal, 16)
            .padding(.vertical, 11)
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
            .background(Theme.inset, in: shape)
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
