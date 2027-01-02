import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// The questions the session waits on, one at a time: what is asked, its
/// options as buttons, and a field for an answer in the person's own words.
/// The whole form scrolls with the transcript. Choosing an option never
/// sends the answer; only the composer's Send does. The composer is the
/// regular one: the "+" menu, the answer field, and Send at its trailing
/// edge, with the model and effort in its footer.
///
/// Every answer in progress lives in the session's `QuestionStore`, so a
/// fold, a rotation or a trip to the Board and back changes nothing.
struct QuestionDock: View {
    let scope: SessionScope
    let answered: () -> Void

    /// The last send was not written.
    @State private var sendFailed = false

    var body: some View {
        let store = scope.questions
        if let (batch, active) = store.onShow {
            VStack(alignment: .leading, spacing: Space.s) {
                QuestionFields(
                    batch: batch,
                    question: active,
                    answer: store.answers[active.key],
                    act: { act($0, on: active, in: batch) }
                )
                QuestionComposer(
                    scope: scope, batch: batch, active: active, sendFailed: $sendFailed, answered: answered
                )
            }
            .onChange(of: batch.id) { sendFailed = false }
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
        case .written(let text):
            let blank = text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            store.setResolution(blank ? nil : .free(text: text), for: question.key)
        case .note(let note):
            store.setNote(note, for: question.key)
        case .show(let key):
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
    case written(String)
    case note(String)
    /// Show another question of the batch.
    case show(key: AskQuestion.ID)
}

/// The question's heading, prompt, and options as buttons.
private struct QuestionFields: View {
    let batch: AskBatch
    let question: AskQuestion
    let answer: AskAnswer?
    let act: (QuestionAction) -> Void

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
                if case .option? = answer?.resolution {
                    TextField("Add a note (optional)", text: Binding(
                        get: { answer?.note ?? "" }, set: { act(.note($0)) }), axis: .vertical)
                        .lineLimit(4)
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
}

/// The question's composer: the regular capsule, where the field holds the
/// answer in the person's own words and Send takes the batch to the session.
/// The field is always there; typing in it replaces a chosen option, and
/// choosing an option sets the typed answer aside, to come back on a tap.
private struct QuestionComposer: View {
    let scope: SessionScope
    let batch: AskBatch
    let active: AskQuestion
    @Binding var sendFailed: Bool
    /// The person's answers were written to be sent.
    let answered: () -> Void

    /// Whether the field has the keyboard.
    @State private var focused = false
    @State private var selection = ComposerSelection()
    /// The model or effort picker the person opened from the composer.
    @State private var invoked: SessionCommand?
    @Environment(AppModel.self) private var app: AppModel?

    private var store: QuestionStore { scope.questions }
    private var answer: AskAnswer? { store.answers[active.key] }

    /// Whether the person is writing an answer: the field has the keyboard or
    /// holds a typed answer, or a picker is open. The capsule rests on one row
    /// until then.
    private var isAnswering: Bool { focused || invoked != nil || freeText?.isEmpty == false }

    /// The questions in the batch that hold no answer yet.
    private var unanswered: [AskQuestion.ID] {
        batch.questions.filter { store.answers[$0.key]?.resolution == nil }.map(\.key)
    }

    var body: some View {
        let next = Self.nextToAnswer(
            after: active, in: batch, answered: answer?.resolution != nil,
            unanswered: unanswered)
        VStack(alignment: .leading, spacing: 0) {
            if sendFailed {
                // The store does not say why, so neither does this.
                Text(
                    "Couldn't send your answer",
                    comment: "On a question: the answers could not be sent. The person's choices stay, to send again.")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
                    .padding(.leading, 12)
                    .padding(.bottom, 6)
            }
            // The capsule rests on one row and opens upward while the person
            // writes, as the conversation's composer does.
            ComposerCapsule(stacksField: isAnswering) {
                AddMenu(count: 0, acceptsFiles: false, acceptsAttachments: false, preparing: 0,
                        stage: { _ in }, pasteText: paste)
            } field: {
                field
            } action: {
                InkIconButton(
                    batch.questions.count > 1
                        ? "Send answers" : "Send answer",
                    systemImage: "paperplane.fill"
                ) {
                    send()
                }
                .disabled(!canSend)
                .accessibilityHint(canSend ? Text(verbatim: "") : unansweredHint)
                .accessibilityIdentifier("dock.question.send")
            } footer: {
                HStack(alignment: .center, spacing: Space.s) {
                    Spacer(minLength: 0)
                    // The model and effort take the footer's room only while the
                    // person is answering; at rest the row holds the field alone.
                    if isAnswering {
                        ComposerModelEffort(scope: scope, open: { invoked = $0 })
                    }
                }
            }
        }
        // The ways on from this question: to the next question that needs an
        // answer, and to the next session that waits, leaving this one open.
        // They sit under the composer, where they have their own room in either
        // pose.
        HStack(alignment: .center, spacing: Space.m) {
            if let next, !canSend {
                Button {
                    // The next question may take an option, so the keyboard goes
                    // and the question gets its room back.
                    focused = false
                    store.setActive(next, in: batch.id)
                } label: {
                    Label {
                        Text("Next question", comment: "Button that moves to the next question that still needs an answer.")
                    } icon: {
                        Image(systemName: "arrow.right")
                    }
                }
                .buttonStyle(.quiet)
                .accessibilityIdentifier("dock.question.continue")
            }
            SkipDecision { $0 === scope }
            Spacer(minLength: 0)
        }
        .padding(.leading, Space.m)
        .padding(.top, Space.s)
        .sheet(item: $invoked) { command in
            SessionCommandSheet(command: command, scope: scope)
        }
        .onChange(of: focused) { _, gained in
            // An option chosen over a typed answer sets that text aside; the
            // field gives it back as soon as the person comes to write again.
            // An option chosen with nothing typed stays until the person types.
            if gained, store.hasOwnAnswerSetAside(for: active.key) { store.writeOwnAnswer(for: active.key) }
        }
        .onChange(of: answer?.resolution) { _, resolution in
            // An option chosen with the keyboard still up leaves the field, so
            // the next tap on the field is a fresh arrival and brings the
            // typed answer back.
            if case .option = resolution { focused = false }
        }
    }

    /// The answer in the person's own words. The placeholder says so until
    /// an option is chosen; a chosen option keeps its place in the field as
    /// the note's companion, and the note sits with the options above.
    private var field: some View {
        ComposerTextView(
            text: { freeText ?? "" }, didEdit: { text, _ in
                // A blank answer is no answer, so the batch cannot go on it.
                store.setResolution(
                    text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? nil : .free(text: text),
                    for: active.key)
            },
            selection: $selection,
            focused: $focused,
            mentions: { [] },
            attachmentRanges: { [] },
            accessibilityIdentifier: "dock.question.otherField",
            accessibilityLabel: String(localized: "Your answer", comment: "Accessibility label of the field for answering a question in your own words."),
            lines: 4, enterToSend: enterToSend,
            send: { if canSend { send() } },
            steer: {}
        )
        .overlay(alignment: .topLeading) {
            if freeText?.isEmpty ?? true {
                Text("Your answer", comment: "Placeholder of the field for answering a question in your own words.")
                    .textStyle(.message)
                    .foregroundStyle(.placeholder)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
        }
        .id(active.key)
    }

    private var freeText: String? {
        if case .free(let text)? = answer?.resolution { return text }
        return nil
    }

    /// Whether Return sends, which follows the same setting as the
    /// conversation's composer.
    private var enterToSend: Bool { app?.settings.enterToSend ?? true }

    private var unansweredHint: Text {
        batch.questions.count > 1
            ? Text("Answer each question first", comment: "VoiceOver hint on Send answers while a question has no answer.")
            : Text("Choose an answer first", comment: "VoiceOver hint on Send answer while nothing is chosen.")
    }

    private var canSend: Bool {
        store.reply(for: batch.id) != nil && unanswered.isEmpty
    }

    /// Text pasted into the answer field becomes the answer. Pasting over an
    /// option adds to the typed answer the option set aside, as a tap on the
    /// field would bring it back.
    private func paste(_ text: String) {
        if store.hasOwnAnswerSetAside(for: active.key) { store.writeOwnAnswer(for: active.key) }
        let joined = (freeText ?? "") + text
        store.setResolution(.free(text: joined), for: active.key)
        focused = true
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
    /// where the person goes before the batch can be sent.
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
