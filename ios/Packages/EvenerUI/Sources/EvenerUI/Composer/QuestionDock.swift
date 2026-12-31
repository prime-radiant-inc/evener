import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// The questions the session waits on, one at a time: what is asked, its
/// options as buttons, and a field for an answer in the person's own words.
/// The whole form scrolls with the transcript. Choosing an option never
/// sends the answer; only the button at the end of the card does. While an
/// answer or a note is typed in a short window, the card is the question,
/// that field and the button beside it.
///
/// Every answer in progress lives in the session's `QuestionStore`, so a
/// fold, a rotation or a trip to the Board and back changes nothing.
struct QuestionDock: View {
    let scope: SessionScope
    /// The height the transcript shows, clear of its bars and the keyboard.
    let room: CGFloat?
    let answered: () -> Void

    /// The question whose own-words field is open. An open field with
    /// nothing typed is not an answer, so the store does not know about it.
    @State private var writingFor: AskQuestion.ID?
    /// The last send was not written.
    @State private var sendFailed = false
    /// The height of the question as it is drawn while typing.
    @State private var promptHeight: CGFloat = 0
    @Environment(\.typingInShortWindow) private var typing
    @Environment(\.readingBodyFont) private var bodyFont

    var body: some View {
        let store = scope.questions
        if let (batch, active) = store.onShow {
            let fit = typing
                ? TypingCardFit(room: room ?? 0, bodySize: bodyFont.pointSize, questionHeight: promptHeight) : nil
            let actions = QuestionActions(
                store: store, batch: batch, active: active, besideField: typing, sendFailed: $sendFailed,
                answered: answered)
            VStack(alignment: .leading, spacing: Space.s) {
                QuestionFields(
                    batch: batch,
                    question: active,
                    answer: store.answers[active.key],
                    writing: writingFor == active.key,
                    fit: fit,
                    besideField: typing ? actions : nil,
                    promptHeight: $promptHeight,
                    act: { act($0, on: active, in: batch) }
                )
                // Each question has its own field and focus.
                .id(active.key)
                if !typing {
                    let skip = SkipDecision { $0 === scope }
                    ViewThatFits(in: .horizontal) {
                        HStack(spacing: Space.s) {
                            skip
                            actions
                        }
                        VStack(alignment: .trailing, spacing: Space.s) {
                            actions
                            skip
                        }
                    }
                }
            }
            .onChange(of: batch.id) { sendFailed = false }
            .disabled(batch.sending)
            .padding(typing ? 12 : 16)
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
            store.writeOwnAnswer(for: question.key)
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

/// What fits of the card while its field is typed in: one line of the
/// question, one of the answer and the button always; then the line that
/// says Question; then the question's later lines; and what is left for the
/// answer's. The sizes are the card's own measures, in points.
private struct TypingCardFit {
    let showsHeader: Bool
    let questionLines: Int
    let answerLines: Int

    init(room: CGFloat, bodySize: CGFloat, questionHeight: CGFloat) {
        let questionLine = bodySize * 1.5
        let answerLine = bodySize * 1.38
        let endMargin: CGFloat = 16
        let padding: CGFloat = 2 * 12
        let fieldAtOneLine = max(Metrics.minimumTarget, answerLine + 22)
        let header = 20 + Space.s
        var spare = room - endMargin - padding - Space.s - fieldAtOneLine
        showsHeader = spare >= header + questionLine
        if showsHeader { spare -= header }
        questionLines = max(1, Int(spare / questionLine))
        answerLines = min(4, 1 + max(0, Int((spare - questionHeight) / answerLine)))
    }
}

/// Show the next unanswered question or send the completed batch.
private struct QuestionActions: View {
    let store: QuestionStore
    let batch: AskBatch
    let active: AskQuestion
    /// Beside the field being typed in, taking only the width it needs.
    let besideField: Bool
    @Binding var sendFailed: Bool
    /// The person's answers were written to be sent.
    let answered: () -> Void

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
                besideField: besideField,
                show: { store.setActive($0, in: batch.id) },
                send: send)
        }
        .fixedSize(horizontal: besideField, vertical: false)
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
    /// What of the card shows while its field is typed in; nil shows it all.
    let fit: TypingCardFit?
    let besideField: QuestionActions?
    @Binding var promptHeight: CGFloat
    let act: (QuestionAction) -> Void

    /// Whether the person is typing an answer in their own words.
    @FocusState private var writingFocused: Bool

    private var index: Int { batch.questions.firstIndex { $0.key == question.key } ?? 0 }
    private var count: Int { batch.questions.count }

    var body: some View {
        VStack(alignment: .leading, spacing: Space.s) {
            if fit?.showsHeader ?? true {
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
            }
            if let fit {
                prompt(lines: fit.questionLines)
            } else {
                QuestionText(question: question)
            }
            VStack(spacing: Space.s) {
                if fit == nil {
                    ForEach(Array(question.options.enumerated()), id: \.offset) { offset, option in
                        QuestionOptionButton(
                            option: option, multiSelect: question.multiSelect, selected: isSelected(option),
                            choose: { act(.choose(option)) }
                        )
                        .accessibilityIdentifier("dock.question.option.\(offset)")
                    }
                }
                // The same view whatever shape the card takes, so the
                // field keeps the keyboard.
                if fit == nil || writing || freeText != nil {
                    OwnWordsAnswer(
                        text: freeText, open: writing || freeText != nil, focused: $writingFocused,
                        mostLines: fit?.answerLines ?? 4, beside: besideField,
                        write: { act(.write) }, written: { act(.written($0)) })
                }
                if case .option? = answer?.resolution {
                    HStack(alignment: .bottom, spacing: Space.s) {
                        TextField("Add a note (optional)", text: Binding(
                            get: { answer?.note ?? "" }, set: { act(.note($0)) }), axis: .vertical)
                            .lineLimit(fit?.answerLines)
                            .questionField()
                            .accessibilityIdentifier("dock.question.note")
                        besideField
                    }
                }
            }
        }
    }

    /// The question alone, cut to the lines that fit. VoiceOver reads it all.
    private func prompt(lines: Int) -> some View {
        Text(MarkdownLinks.inline(question.question.components(separatedBy: "\n\n")[0]))
            .textStyle(.prose)
            .fontWeight(.semibold)
            .foregroundStyle(Theme.ink)
            .lineLimit(lines)
            .frame(maxWidth: .infinity, alignment: .leading)
            .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { promptHeight = $0 }
            .accessibilityLabel(Text(MarkdownLinks.inline(question.question)))
            .accessibilityIdentifier("dock.question.text")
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
                .fontWeight(.semibold)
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
        .buttonStyle(OptionButtonStyle(selected: selected))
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
    let mostLines: Int
    /// What stands beside the open field, when the card is short.
    let beside: QuestionActions?
    let write: () -> Void
    let written: (String) -> Void

    var body: some View {
        if open {
            HStack(alignment: .bottom, spacing: Space.s) {
                TextField(
                    text: Binding(get: { text ?? "" }, set: { if $0 != (text ?? "") { written($0) } }), axis: .vertical
                ) {
                    Text("Your answer", comment: "Placeholder of the field for answering a question in your own words.")
                }
                .lineLimit(1...mostLines)
                .textStyle(.message)
                .foregroundStyle(Theme.ink)
                .focused(focused)
                .questionField()
                .accessibilityIdentifier("dock.question.otherField")
                // The person asked for the field, so it takes the keyboard. A
                // field restored with its text waits to be tapped.
                .onAppear { if text == nil { focused.wrappedValue = true } }
                beside
            }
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
    let besideField: Bool
    let show: (AskQuestion.ID) -> Void
    let send: () -> Void

    var body: some View {
        Group {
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
        .frame(maxWidth: besideField ? nil : .infinity, alignment: .trailing)
    }

    private var unansweredHint: Text {
        count > 1
            ? Text("Answer each question first", comment: "VoiceOver hint on Send answers while a question has no answer.")
            : Text("Choose an answer first", comment: "VoiceOver hint on Send answer while nothing is chosen.")
    }
}
