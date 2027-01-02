import AppWireTypes
import Foundation
import Observation

// Ported from appwire-client/typescript/askDock.ts (createAskDockStore's
// per-ref state: batches, answers, the visible question, the exclusion
// memory and the send).

/// The questions a session waits on, the person's answers in progress, and
/// sending them.
@MainActor
@Observable
public final class QuestionStore {
    public enum SendOutcome: Hashable, Sendable {
        case sent
        /// Some question still needs an answer, or an answer names an option
        /// the question did not offer.
        case notReady
        /// The batch is gone or already sending.
        case stale
        /// The send was not written; the batch is open again.
        case failed
    }

    public private(set) var batches: [AskBatch] = []
    public private(set) var answers: [AskQuestion.ID: AskAnswer] = [:]
    /// The visible question per batch; a missing entry means the first.
    public private(set) var activeKey: [String: AskQuestion.ID] = [:]

    @ObservationIgnored private let source: any MutationThreadSource
    private(set) var missingBodies: [ThreadItemPosition] = []
    @ObservationIgnored private let send: @MainActor (String) throws -> String?
    /// Keys whose answers this phone sent. They stay hidden even while the
    /// ask_user item is still the newest thing in the transcript, until the
    /// reply's echo moves the resolution boundary past them, unless the
    /// person takes the reply back before it leaves the phone or the hub
    /// refuses it for good.
    @ObservationIgnored private var sentKeys: Set<AskQuestion.ID> = []
    /// The answers each sent reply carried, by the reply's message id.
    @ObservationIgnored private var sentAnswers: [String: [AskQuestion.ID: AskAnswer]] = [:]
    @ObservationIgnored private var mintedBatches = 0

    /// Keep values, never a reader or a live thread. The whole question
    /// guards against reusing a choice after its options changed.
    struct Draft {
        let target: MutationTarget
        let answers: [AskQuestion: AskAnswer]
        let active: AskQuestion?
    }

    @ObservationIgnored var savedDraft: Draft?

    var draft: Draft? {
        if let savedDraft { return savedDraft }
        guard let thread = source.thread, let batch = batches.first(where: { !$0.sending }),
            answers != AskQuestions.seeded([:], for: batch.questions) || activeKey[batch.id] != nil
        else { return nil }
        var edits: [AskQuestion: AskAnswer] = [:]
        for question in batch.questions { edits[question] = answers[question.key] }
        let active = batch.questions.first { $0.key == activeKey[batch.id] }
        return Draft(target: MutationTarget(thread), answers: edits, active: active)
    }

    /// `send` writes the composed reply as the person's own message and
    /// returns that message's id; the composer's `sendText` is the production
    /// one.
    public init(source: any MutationThreadSource, send: @escaping @MainActor (String) throws -> String?) {
        self.source = source
        self.send = send
    }

    /// Folds the thread's live questions into the batches. Call it whenever
    /// the thread changes.
    public func reconcile() {
        let calls = source.thread.map(AskQuestions.pendingCalls) ?? []
        let missing = calls.compactMap { item in
            item.bodyOmitted == true && item.raw == nil ? item.position : nil
        }
        if missing != missingBodies { missingBodies = missing }
        // The numbered reply follows transcript order, even if later calls' arguments arrived first.
        guard missing.isEmpty else { return }
        let live = calls.flatMap(AskQuestions.questions(of:))
        let visible = live.filter { !sentKeys.contains($0.key) }
        let next = AskBatch.reconcile(batches, live: visible) {
            mintedBatches += 1
            return "ask-batch-\(mintedBatches)"
        }
        if let savedDraft, let thread = source.thread {
            self.savedDraft = nil
            if savedDraft.target == MutationTarget(thread), let batch = next.first {
                for question in batch.questions {
                    answers[question.key] = savedDraft.answers[question]
                    if question == savedDraft.active { activeKey[batch.id] = question.key }
                }
            }
        }
        guard next != batches else { return }
        let tracked = Set(next.flatMap { $0.questions.map(\.key) })
        answers = AskQuestions.seeded(answers.filter { tracked.contains($0.key) }, for: next.flatMap(\.questions))
        activeKey = activeKey.filter { batchID, key in
            next.first { $0.id == batchID }?.questions.contains { $0.key == key } ?? false
        }
        batches = next
    }

    /// An outline can identify a pending question before its choices arrive.
    var hasPending: Bool { !batches.isEmpty || !missingBodies.isEmpty }

    /// The batches' questions in transcript order.
    public var questions: [AskQuestion] { batches.flatMap(\.questions) }

    /// Sets a question's resolution. A one-tap answer (a single-select
    /// option, a skip, a fallback) on the visible question moves on to the
    /// next unanswered one. Refused while the question's batch is sending.
    public func setResolution(_ resolution: AskResolution?, for key: AskQuestion.ID) {
        guard !isSending(key) else { return }
        let prior = answers[key] ?? AskAnswer()
        var answer = prior
        if case .free(let text) = prior.resolution, resolution != nil { answer.freeDraft = text }
        if case .free = resolution { answer.freeDraft = nil }
        answer.resolution = resolution
        answers[key] = answer
        guard let resolution, prior.resolution == nil,
            let batch = batches.first(where: { $0.questions.contains { $0.key == key } }),
            let index = batch.questions.firstIndex(where: { $0.key == key }),
            activeKey[batch.id] == nil || activeKey[batch.id] == key,
            Self.advancesOnAnswer(multiSelect: batch.questions[index].multiSelect, resolution: resolution),
            let next = nextUnanswered(in: batch, after: index)
        else { return }
        activeKey[batch.id] = next
    }

    public func writeOwnAnswer(for key: AskQuestion.ID) {
        guard let answer = answers[key] else { return }
        if case .free = answer.resolution { return }
        setResolution(answer.freeDraft.map { .free(text: $0) }, for: key)
    }

    /// Whether a typed answer was set aside when an option was chosen over it.
    public func hasOwnAnswerSetAside(for key: AskQuestion.ID) -> Bool {
        guard let answer = answers[key], case .option = answer.resolution else { return false }
        return answer.freeDraft != nil
    }

    public func setNote(_ note: String, for key: AskQuestion.ID) {
        guard !isSending(key) else { return }
        answers[key, default: AskAnswer()].note = note
    }

    public func setActive(_ key: AskQuestion.ID, in batchID: String) {
        guard batches.first(where: { $0.id == batchID })?.questions.contains(where: { $0.key == key }) == true else { return }
        activeKey[batchID] = key
    }

    /// Whether the card went from one question to the other because the
    /// person moved it, by a step or a one-tap answer. The hub only adds
    /// questions at a batch's end and takes them away, so while the question
    /// that was on show is still in its batch, no other takes its place
    /// unless the person moves there.
    public func personMoved(from previous: AskQuestion.ID?, to current: AskQuestion.ID?) -> Bool {
        guard let previous, let current, previous != current else { return false }
        return batches.contains { batch in
            let keys = batch.questions.map(\.key)
            return keys.contains(previous) && keys.contains(current)
        }
    }

    /// The reply this batch would send, or nil when it is not ready.
    public func reply(for batchID: String) -> String? {
        guard missingBodies.isEmpty, let batch = batches.first(where: { $0.id == batchID }) else { return nil }
        return AskQuestions.reply(to: batch.questions, answers: answers)
    }

    /// Sends the batch's composed answers. The batch is frozen while the
    /// send is written; once written, its questions leave the dock and stay
    /// hidden until the reply's echo resolves them.
    @discardableResult
    public func send(_ batchID: String) -> SendOutcome {
        guard let index = batches.firstIndex(where: { $0.id == batchID }), !batches[index].sending else { return .stale }
        guard let text = reply(for: batchID) else { return .notReady }
        batches[index].sending = true
        let messageID: String?
        do {
            messageID = try send(text)
        } catch {
            if let index = batches.firstIndex(where: { $0.id == batchID }) { batches[index].sending = false }
            return .failed
        }
        let batch = batches[index]
        let keys = Set(batch.questions.map(\.key))
        sentKeys.formUnion(keys)
        if let messageID { sentAnswers[messageID] = answers.filter { keys.contains($0.key) } }
        answers = answers.filter { !keys.contains($0.key) }
        activeKey[batchID] = nil
        batches.remove(at: index)
        return .sent
    }

    /// Offers again, with the answers it gave, what a reply answered that
    /// provably did not reach the session (the person took it back before it
    /// left the phone, or the hub refused it for good), as far as the session
    /// still waits for it. A message that carried no answers changes nothing.
    func takeBack(_ messageID: String) {
        guard let given = sentAnswers.removeValue(forKey: messageID) else { return }
        sentKeys.subtract(given.keys)
        answers.merge(given) { _, taken in taken }
        reconcile()
    }

    private func isSending(_ key: AskQuestion.ID) -> Bool {
        batches.contains { $0.sending && $0.questions.contains { $0.key == key } }
    }

    private func nextUnanswered(in batch: AskBatch, after index: Int) -> AskQuestion.ID? {
        let count = batch.questions.count
        for step in 1..<max(count, 1) {
            let question = batch.questions[(index + step) % count]
            if answers[question.key]?.resolution == nil { return question.key }
        }
        return nil
    }

    private static func advancesOnAnswer(multiSelect: Bool, resolution: AskResolution) -> Bool {
        switch resolution {
        case .skip, .fallback: true
        case .option: !multiSelect
        case .free, .decide: false
        }
    }
}
