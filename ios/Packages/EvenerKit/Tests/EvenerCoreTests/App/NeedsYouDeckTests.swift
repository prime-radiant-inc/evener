import EvenerCore
import Testing

/// The Board and the conversation share a queue of real waiting sessions.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct NeedsYouDeckTests {
    @Test func theBoardAndDeckStartWithTheNewestSessionIncludingFailures() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let order = [DemoHub.ref(of: .approval), DemoHub.ref(of: .question), DemoHub.ref(of: .failed)]
        #expect(hub.board.bands.needsYou.map(\.ref) == order)
        #expect(hub.deck.cards.map(\.ref) == order)
        #expect(hub.deck.next(after: order[1]) == order[2])
    }

    @Test func leavingAQuestionPendingRestoresEditsAfterTheLastScopeWasReleased() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let ref = DemoHub.ref(of: .question)
        let router = harness.app.router
        router.open(ref)
        var scope = try #require(hub.conversation)
        try await settled("the question arrives") { !scope.questions.questions.isEmpty }
        let question = try #require(scope.questions.questions.first)
        let label = try #require(question.options.last?.label)
        let turns = scope.thread.model?.turns.map(\.id)
        let custom = AskResolution.free(text: "Two weeks offline")
        for resolution in [custom, .option(labels: [label])] {
            let answer = AskAnswer(resolution: resolution, note: "Keep saved stations")
            scope.questions.setResolution(resolution, for: question.key)
            scope.questions.setNote(answer.note, for: question.key)
            let destination = try #require(hub.deck.next(from: scope))
            weak let departed = scope
            harness.app.deferDecision(from: scope, to: destination)
            scope = try #require(hub.conversation)
            try #require(scope.ref == destination && scope.ref != ref)
            #expect(scope.questions.answers.isEmpty)
            // The Board still subscribes to this thread independently of its reader.
            try await settled("the question reader was disposed") { departed == nil }
            router.open(ref)
            let reopened = try #require(hub.conversation)
            try await settled("the same question is still open") { reopened.questions.questions.first == question }
            #expect(reopened.thread.model?.turns.map(\.id) == turns)
            #expect(reopened.questions.answers[question.key]?.resolution == answer.resolution)
            #expect(reopened.questions.answers[question.key]?.note == answer.note)
            scope = reopened
        }
        scope.questions.writeOwnAnswer(for: question.key)
        #expect(scope.questions.answers[question.key]?.resolution == custom)

        router.open(DemoHub.ref(of: .approval))
        let approval = try #require(hub.conversation)
        try await settled("the approval arrives") { !approval.approvals.pending.isEmpty }
        let pending = approval.approvals.pending
        harness.app.deferDecision(from: approval, to: try #require(hub.deck.next(from: approval)))
        #expect(hub.conversation?.ref == ref)
        router.open(approval.ref)
        let returned = try #require(hub.conversation)
        try await settled("the same approval still waits") { returned.approvals.pending == pending }

        harness.app.leaveDemo()
        harness.app.exploreDemo()
        let other = try #require(harness.app.hub)
        router.open(ref)
        let fresh = try #require(other.conversation)
        try await settled("the new hub offers the same question") { fresh.questions.questions.first == question }
        #expect(fresh.questions.answers[question.key] == nil)
    }

    @Test func onlyTheVisibleDecisionCanDeferAndItCanReturnToTheSessionBeneath() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let router = harness.app.router
        let question = DemoHub.ref(of: .question)
        router.open(question)
        let approval = hub.open(DemoHub.ref(of: .approval))
        defer { approval.release() }
        router.push(.session(ref: approval.scope.ref))
        try await settled("the linked session asks for approval") { !approval.scope.approvals.pending.isEmpty }
        let next = try #require(hub.deck.next(from: approval.scope))
        try #require(next == question)
        router.present(.settings)
        harness.app.deferDecision(from: approval.scope, to: next)
        #expect(router.sheet == .settings)
        router.dismissSheet()
        #expect(router.visibleConversation == approval.scope.ref)
        harness.app.deferDecision(from: approval.scope, to: next)
        #expect(router.visibleConversation == question)
        #expect(router.path.isEmpty)
        #expect(!approval.scope.approvals.pending.isEmpty)
    }

    @Test func theDeckOffersTheSessionAfterTheConversationOnScreenNotTheQueuesHead() async throws {
        let (_, hub) = try await AppHarness.exploring(.busy)
        let cards = hub.deck.cards
        try #require(cards.count == 6)
        #expect(cards.filter { $0.row.state == .failed }.count == 2)
        for (current, next) in zip(cards, cards.dropFirst()) {
            #expect(hub.deck.next(after: current.ref) == next.ref)
        }
        // A conversation the deck does not hold starts at the head.
        #expect(hub.deck.next(after: DemoHub.ref(of: .working)) == cards[0].ref)
    }

    @Test func theDeckWrapsAtItsEndAndOffersNothingWhenItIsEmpty() async throws {
        let (_, hub) = try await AppHarness.exploring(.busy)
        let cards = hub.deck.cards
        #expect(hub.deck.next(after: cards[cards.count - 1].ref) == cards[0].ref)
        #expect(hub.deck.next(after: nil) == cards[0].ref)

        let (_, empty) = try await AppHarness.exploring(.empty)
        #expect(empty.deck.next(after: nil) == nil)
    }

    @Test func anAnsweredQuestionsStaleRowDoesNotHoldTheTapsStartingPoint() async throws {
        let (harness, hub) = try await AppHarness.exploring(.busy)
        let cards = hub.deck.cards
        let questionIndex = try #require(cards.firstIndex { $0.ref == DemoHub.ref(of: .question) })
        // The successor and the head differ.
        try #require(cards[questionIndex].row.state == .question)
        try #require(questionIndex > 0 && questionIndex < cards.count - 1)

        harness.app.router.open(DemoHub.ref(of: .question))
        let scope = try #require(hub.conversation)
        try #require(scope.thread.model == nil && scope.boardRow?.state == .question)
        #expect(scope.awaitsQuestionOrApproval)
        try await settled("the question arrives") { scope.attention == .question }
        #expect(scope.awaitsQuestionOrApproval)
        // Before the answer, the conversation's own row is the starting
        // point: the tap opens what follows it in the Board's order.
        #expect(hub.deck.next(from: scope) == cards[questionIndex + 1].ref)

        let question = try #require(scope.questions.questions.first)
        scope.questions.setResolution(.option(labels: [question.options[0].label]), for: question.key)
        let batch = try #require(scope.questions.batches.first)
        #expect(scope.questions.send(batch.id) == .sent)

        // The send clears the question store at once, but the Board's row
        // stays until its next navigation refresh. While it sits in the
        // deck, the tap must open the queue's head, as it does once the
        // refresh drops the row — not the row after the stale one.
        #expect(hub.deck.cards.map(\.ref) == cards.map(\.ref))
        #expect(scope.boardRow?.state == .question)
        #expect(!scope.awaitsQuestionOrApproval)
        #expect(hub.deck.next(after: DemoHub.ref(of: .question)) == cards[questionIndex + 1].ref)
        #expect(hub.deck.next(from: scope) == cards[0].ref)
    }

    @Test func aPressKeepsItsDestinationThroughReorderingAndNeverSubstitutesADifferentSession() async throws {
        let (harness, hub) = try await AppHarness.exploring(.busy)
        let question = try #require(hub.deck.cards.last { $0.row.state == .question })
        harness.app.router.open(question.ref)
        let scope = try #require(hub.conversation)
        try await settled("the question arrives") { scope.attention == .question }
        let failed = try #require(hub.deck.cards.first { $0.ref == DemoHub.ref(of: .failed) })
        let pressed = try #require(hub.deck.next(from: scope))
        try #require(pressed == failed.ref)
        try await settled("the failed card can retry") { failed.isAnswerable }
        #expect(failed.retry())
        try await settled("retry removes the destination") { !hub.deck.cards.contains { $0.ref == pressed } }
        harness.app.deferDecision(from: scope, to: pressed)
        #expect(hub.conversation === scope)
        try await harness.advancing(until: "the retried session needs an approval") {
            hub.deck.cards.contains { $0.ref == pressed && $0.row.state == .approval }
        }
        let waiting = try #require(hub.deck.next(from: scope))
        hub.board.selectLiveOrder(.lastActivity)
        try await settled("recent activity moves the retried session to the head") { hub.deck.cards.first?.ref == pressed }
        #expect(hub.deck.next(from: scope) != waiting)
        harness.app.deferDecision(from: scope, to: waiting)
        #expect(hub.conversation?.ref == waiting)
        harness.app.deferDecision(from: scope, to: DemoHub.ref(of: .approval))
        #expect(hub.conversation?.ref == waiting)
    }

    @Test func anAnsweredQuestionAtTheQueuesHeadDoesNotReopenTheConversationOnScreen() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .approval))
        let approval = try #require(hub.conversation)
        try await settled("the approval arrives") { !approval.approvals.pending.isEmpty }
        await approval.approvals.resolve(try #require(approval.approvals.pending.first), approve: true)
        try await settled("the question heads the queue") { hub.deck.cards.first?.ref == DemoHub.ref(of: .question) }
        let cards = hub.deck.cards
        try #require(cards.count > 1 && cards[0].ref == DemoHub.ref(of: .question))

        harness.app.router.open(DemoHub.ref(of: .question))
        let scope = try #require(hub.conversation)
        try await settled("the question arrives") { scope.attention == .question }
        // While the question waits at the head, the tap opens what follows
        // it in the Board's order.
        #expect(hub.deck.next(from: scope) == cards[1].ref)

        let question = try #require(scope.questions.questions.first)
        scope.questions.setResolution(.option(labels: [question.options[0].label]), for: question.key)
        let batch = try #require(scope.questions.batches.first)
        #expect(scope.questions.send(batch.id) == .sent)

        // The answered question's stale row still heads the deck until the
        // Board's next refresh. The tap must open what follows it, not the
        // stale row — the conversation already on screen.
        #expect(hub.deck.cards.map(\.ref) == cards.map(\.ref))
        #expect(hub.deck.next(from: scope) == cards[1].ref)
    }

    @Test func aDecidedApprovalsStaleRowDoesNotHoldTheTapsStartingPoint() async throws {
        let (harness, hub) = try await AppHarness.exploring(.busy)
        let cards = hub.deck.cards
        let approvalIndex = try #require(cards.firstIndex { $0.ref == DemoHub.ref(of: .approval) })
        try #require(cards[approvalIndex].row.state == .approval)
        try #require(approvalIndex > 0 && approvalIndex < cards.count - 1)

        harness.app.router.open(DemoHub.ref(of: .approval))
        let scope = try #require(hub.conversation)
        try await settled("the approval arrives") { scope.attention == .approval }
        // While the approval waits, the conversation's own row is the
        // starting point: the tap opens what follows it in the Board's order.
        #expect(hub.deck.next(from: scope) == cards[approvalIndex + 1].ref)

        let approval = try #require(scope.approvals.pending.first)
        // The decision awaits its thread reread, and the resolve publishes a
        // navigation invalidation that could refresh the Board first and
        // rightly drop the stale row mid-test. Pausing the Board holds that
        // refresh off until the assertions have named the tap's target.
        hub.board.pause()
        defer { hub.board.resume() }
        await scope.approvals.resolve(approval, approve: true)

        // The decision is acknowledged at once, but the Board's row stays
        // until its next navigation refresh. While it sits in the deck, the
        // tap must open the queue's head — as it does once the refresh drops
        // the row — not the row after the stale one.
        #expect(hub.deck.cards.map(\.ref) == cards.map(\.ref))
        #expect(hub.deck.next(from: scope) == cards[0].ref)
    }
}
