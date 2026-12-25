import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// One session's transcript, set to be read for a long stretch: what the
/// agent wrote as a page of prose, what the person wrote as bubbles, and
/// the machinery between them as quiet lines, all at the same reading edge.
///
/// The shell puts it in the conversation's frame, which fills the space
/// above the dock and, on a folded Duo, ends it above the fold. A delegate's
/// transcript is this same view pushed with no dock.
///
/// The view draws `scope.presentation`, which arranges the transcript into
/// one flat list of blocks and remembers what the person opened, what they
/// searched for and where they were reading. Nothing here outlives the
/// view but what that model holds, so a fold or a rotation changes only
/// geometry.
struct TranscriptView: View {
    let scope: SessionScope
    /// Only the interactive conversation can answer questions or approvals.
    var decisionMade: (() -> Void)? = nil
    @Environment(AppModel.self) private var app

    var body: some View {
        let presentation = scope.presentation
        ZStack {
            if presentation.isReady {
                TranscriptPage(scope: scope, presentation: presentation, decisionMade: decisionMade)
            } else {
                TranscriptWaiting(scope: scope)
            }
        }
        .onAppear { scope.beganReading() }
        .onChange(of: app.router.visibleConversation) { _, ref in
            if ref != scope.ref {
                presentation.cancelBoardHit()
                presentation.cancelLocatedHistoryPaging()
            }
        }
        .safeAreaInset(edge: .top, spacing: 0) {
            if scope.transcript.showsSavedHistoryNotice {
                Label {
                    if scope.transcript.savedHistoryHasEarlierTurns {
                        Text("Saved on this iPhone. Earlier history needs a connection.")
                    } else {
                        Text("Saved on this iPhone")
                    }
                } icon: { Image(systemName: "iphone") }
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, Metrics.pageMargin)
                .padding(.vertical, 6)
                .background(Theme.paper)
                .accessibilityIdentifier("transcript.saved")
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript")
    }
}

/// What stands in for a transcript that has not been read yet. A slow read
/// shows progress; a failed read explains that the app will resume on retry
/// or reconnect. The read is the app's to retry, so nothing here asks.
private struct TranscriptWaiting: View {
    let scope: SessionScope
    @Environment(AppModel.self) private var app

    @State private var isSlow = false

    var body: some View {
        ZStack {
            if scope.thread.readFailure?.permanent == true {
                Text("Couldn't load this conversation", comment: "In place of a transcript the hub will not serve.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                    .multilineTextAlignment(.leading)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(Metrics.pageMargin)
                    .accessibilityIdentifier("transcript.unavailable")
            } else if app.hub?.reach == .unreachable {
                ContentUnavailableView("Conversation isn’t saved on this iPhone", systemImage: "wifi.slash",
                                       description: Text("It will open when the hub reconnects."))
                    .accessibilityIdentifier("transcript.uncached")
            } else if scope.thread.readFailure != nil {
                ContentUnavailableView("Conversation couldn’t load", systemImage: "arrow.clockwise",
                                       description: Text("Evener will try again when the hub is ready."))
                    .accessibilityIdentifier("transcript.readFailure")
            } else if isSlow {
                ProgressView()
                    .accessibilityLabel(Text("Loading the conversation", comment: "VoiceOver label of the progress mark shown while a transcript loads slowly."))
                    .accessibilityIdentifier("transcript.loading")
            }
            // A message sent before the conversation was read shows at once,
            // where the transcript's end will be.
            let pending = scope.transcript.pending
                .inTranscript(dockShowsWaiting: scope.transcript.dockShowsWaiting).shown
            if !pending.isEmpty {
                VStack(spacing: 12) {
                    ForEach(pending) {
                        PendingBubble(pending: $0, model: scope.thread.model, composer: scope.composer)
                    }
                }
                .padding(Metrics.pageMargin)
                .frame(maxHeight: .infinity, alignment: .bottom)
            }
        }
        .task {
            try? await Task.sleep(for: .seconds(1.5))
            if !Task.isCancelled { isSlow = true }
        }
    }
}

/// How much of a card a reader can see, in a scroll view showing
/// `viewport`.
struct CardSight: Equatable {
    /// Any of the card is on screen.
    var showing = false
    /// The card is what the reader is looking at: at least half of what
    /// could show of it does.
    var lookedAt = false

    init() {}

    init(card: CGRect, in viewport: CGRect) {
        let height = card.intersection(viewport).height
        showing = height > 0
        lookedAt = showing && height >= min(card.height, viewport.height) / 2
    }
}

/// The transcript's page: its blocks in one lazy list, the pill that leads
/// back to the live end, and Find's bar.
private struct TranscriptPage: View {
    let scope: SessionScope
    let presentation: TranscriptPresentation
    let decisionMade: (() -> Void)?

    /// The identity of the page's end: the margin under its last row,
    /// question card included.
    static let endID = "transcript.end"
    /// The question is the last card of the transcript.
    static let questionID = "transcript.question"

    private var hasApproval: Bool { decisionMade != nil && !scope.approvals.pending.isEmpty }
    private var activeQuestion: AskQuestion.ID? {
        decisionMade != nil && !hasApproval ? scope.questions.onShow?.question.key : nil
    }

    @Environment(AppModel.self) private var app
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @Environment(\.dynamicTypeSize) private var textSize
    @Environment(\.readingCodeDynamicType) private var codeSize
    @Environment(\.readingTextScale) private var textScale
    @Environment(\.readingCodeScale) private var codeScale
    @Environment(\.readingBodyFont) private var bodyFont
    @Environment(\.comfortableSpacing) private var comfortableSpacing
    @Environment(\.conversationHeadingHidden) private var headingHidden
    @Environment(\.transcriptUnderHeading) private var underHeading
    @Environment(\.triageReachOverTranscript) private var triageReach
    @State private var position: ScrollPosition
    // Keyboard actions read the latest geometry without invalidating the
    // transcript on every point of a finger scroll.
    private final class ReadingWindow {
        var watch: TranscriptEndWatch?
        var follower = TranscriptEndFollower()
        /// The approval card is what the reader is looking at.
        var atApproval = false
        /// Where the person's scroll began, until it comes to rest.
        var scrollStart: TranscriptEndWatch?
        var top: CGFloat { watch?.readableTop ?? 0 }
        /// The height of the bars over the transcript's top. The large
        /// heading is one of them, so hiding it never gives back more room
        /// than this.
        var topInset: CGFloat = 0
        /// This scroll has been too near the live end for the heading to
        /// hide. A coast that carries the reader clear hides it then.
        var leavingEnd = false

        /// Hiding the heading gives its room to the bottom of the readable
        /// part. Near the live end that would bring the end back into sight
        /// and undo the reader's scroll.
        func hidingHeadingKeepsEndAway(from watch: TranscriptEndWatch) -> Bool {
            watch.endStaysOutOfSight(givingRoomBelow: topInset)
        }
    }
    @State private var readingWindow = ReadingWindow()
    @State private var viewportHeight: CGFloat?
    @State private var visibleBlocks: [String] = []
    /// Where the list divides its rows. A row below the last match has an
    /// id of its own, so the page asks here for the row a block is in.
    @State private var division = RowDivision()
    /// Any of the approval card is on screen.
    @State private var approvalInSight = false
    @State private var shelf = TranscriptImageShelf()
    /// The image opened to the full screen.
    @State private var viewing: AttachmentImage?
    /// The top of the loaded transcript is within reach of a short scroll.
    @State private var nearTop = false
    /// A target held while the list measures the rows around it. The hold
    /// ends when the person scrolls.
    @State private var opening: String?
    /// What the scroll view is doing: still, under the person's finger,
    /// coasting, or moving where the app sent it.
    @State private var phase = ScrollPhase.idle
    /// The last of the content is in sight.
    @State private var isAtEnd = false
    /// The changing title inset can briefly put the list at a scroll boundary.
    @State private var headingMoving = false
    @GestureState private var revealedTime: CGFloat = 0
    /// While a wide block or photo strip moves sideways, the page stays still.
    @State private var sidewaysScrolling = false

    init(scope: SessionScope, presentation: TranscriptPresentation, decisionMade: (() -> Void)?) {
        self.scope = scope
        self.presentation = presentation
        self.decisionMade = decisionMade
        // The scroll view's first layout is already at the place it opens
        // at, so it never passes the live end on the way and takes the
        // person for someone reading there.
        let start = presentation.startBlockID
        opening = start
        position = start.map { ScrollPosition(id: $0, anchor: .top) } ?? ScrollPosition(idType: String.self)
    }
    /// Ends this view's standing as a reader of older pages.
    @State private var stopReading: (@MainActor () -> Void)?
    /// The point a match's block shares with the page where the block is
    /// taller, so the match's line is in sight. Find's bar and the keyboard
    /// leave another room, so it holds only while Find is as it was.
    @State private var matchRest: (anchor: String, finding: Bool, point: UnitPoint)?

    // A line of prose is comfortable to about seventy characters. The
    // column grows with the text size, so the count holds at every size.
    @ScaledMetric(relativeTo: .body) private var measure: CGFloat = 640

    var body: some View {
        followed
            .onChange(of: canRevealBoardApproval, initial: true) { _, canReveal in
                guard canReveal else { return }
                app.router.consumeApprovalReveal(for: scope.ref)
                if hasApproval { showApproval() }
            }
            .onChange(of: hasApproval, initial: true) { _, pending in
                if pending, opening == nil, presentation.isFollowing, presentation.find == nil, !presentation.showingLocatedHistory {
                    showApproval()
                } else if !pending, opening == TranscriptList.approvalID {
                    goToEnd(animated: false)
                }
            }
            // The next request takes the card's place, where the reader's
            // offset shows its middle: a reader at the card goes to its
            // start, with Find still open if it was.
            .onChange(of: scope.approvals.pending.first?.escalationId) { previous, next in
                guard previous != nil, next != nil, hasApproval,
                      !presentation.showingLocatedHistory, readingWindow.atApproval else { return }
                scrollToApproval()
            }
            // Open each question on its prompt. One that arrives leaves a
            // reader who is away from the end where they are; one the person
            // moved the card to shows its prompt wherever they are.
            .onChange(of: activeQuestion, initial: true) { previous, question in
                if question != nil, opening == nil,
                   presentation.isFollowing || scope.questions.personMoved(from: previous, to: question),
                   presentation.find == nil, !presentation.showingLocatedHistory {
                    showQuestion()
                } else if question == nil, opening == TranscriptPage.questionID {
                    goToEnd(animated: false)
                }
            }
            // The way back to the end floats centred just above the dock, on
            // the line the floating triage button takes at the trailing edge.
            .overlay(alignment: .bottom) {
                // Away from the end is the transcript's own word for it, and
                // only while the end is out of sight: a place held near the
                // end, with the end on screen, is at the end to the eye.
                if hasApproval || (presentation.find == nil && !presentation.showingLocatedHistory) {
                    JumpToLatest(presentation: presentation, endInSight: isAtEnd, hasApproval: hasApproval,
                                 approvalInSight: approvalInSight,
                                 questionInSight: visibleBlocks.contains(TranscriptPage.questionID)) {
                        if hasApproval {
                            showApproval()
                        } else if activeQuestion != nil {
                            showQuestion()
                        } else {
                            goToEnd(animated: true)
                        }
                    }
                }
            }
            .safeAreaBar(edge: .top, spacing: 0) {
                if presentation.find != nil {
                    VStack(spacing: 0) {
                        if presentation.boardHitUnavailable {
                            unavailableBoardHit
                        }
                        FindBar(presentation: presentation, near: { topID })
                            .id(presentation.findsOpenedWithOwnWords)
                    }
                } else if presentation.showingLocatedHistory {
                    locatedHistoryControls
                } else if presentation.isSeekingBoardHit {
                    HStack(spacing: 8) {
                        ProgressView().controlSize(.small)
                        Text("Finding indexed message").textStyle(.caption)
                        Spacer()
                        Button("Cancel", systemImage: "xmark") { presentation.cancelBoardHit() }
                            .labelStyle(.iconOnly)
                            .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                    }
                    .padding(.horizontal, Metrics.pageMargin)
                    .accessibilityIdentifier("transcript.searchHit.seeking")
                }
            }
            .fullScreenCover(item: $viewing) { image in
                ImageViewer(image: image, shelf: shelf)
            }
    }

    private var canRevealBoardApproval: Bool {
        decisionMade != nil && app.router.pendingApprovalReveal == scope.ref
            && scope.thread.model != nil && !scope.thread.isReading && scope.thread.readFailure == nil
    }

    @ViewBuilder private var unavailableBoardHit: some View {
        let message = Text("The indexed message is unavailable.")
            .textStyle(.caption)
            .foregroundStyle(Theme.inkSecondary)
            .accessibilityIdentifier("transcript.find.boardHit")
        #if DEBUG
        if CommandLine.arguments.contains("-board-hit-diagnostics") {
            message.accessibilityValue(presentation.boardHitDiagnostic)
        } else {
            message
        }
        #else
        message
        #endif
    }

    private var locatedHistoryControls: some View {
        VStack(spacing: 2) {
            HStack(spacing: 12) {
                Button("Earlier", systemImage: "arrow.up") { presentation.pageLocatedHistory(earlier: true) }
                    .disabled(!presentation.locatedHistoryHasEarlier || presentation.loadingLocatedHistory)
                    .accessibilityIdentifier("transcript.locatedHistory.earlier")
                Button("Later", systemImage: "arrow.down") { presentation.pageLocatedHistory(earlier: false) }
                    .disabled(!presentation.locatedHistoryHasLater || presentation.loadingLocatedHistory)
                    .accessibilityIdentifier("transcript.locatedHistory.later")
                Spacer()
                if presentation.loadingLocatedHistory { ProgressView().controlSize(.small) }
                Button("Live", systemImage: "arrow.down.to.line") { presentation.leaveLocatedHistory() }
                    .accessibilityIdentifier("transcript.locatedHistory.latest")
            }
            .frame(minHeight: Metrics.minimumTarget)
            Text("Reading history")
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityIdentifier("transcript.locatedHistory.label")
            if presentation.locatedHistoryFailed { Text("Couldn't load adjacent messages.").foregroundStyle(Theme.inkSecondary) }
        }
        .textStyle(.caption)
        .padding(.horizontal, Metrics.pageMargin)
    }

    /// The block, passage or card at the top of the page.
    private var topID: String? {
        position.viewID(type: String.self).map(RowDivision.blockID(ofRow:))
    }

    /// The list, in a column of readable width.
    private var list: some View {
        let demand = presentation.visibleDemand(for: visibleBlocks)
        return ScrollViewReader { scroll in
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    TranscriptList(scope: scope, presentation: presentation, shelf: shelf, division: division,
                                   approvalDecided: hasApproval ? decisionMade : nil,
                                   approvalSighted: { sight in
                                       approvalInSight = sight.showing
                                       readingWindow.atApproval = sight.lookedAt
                                   },
                                   questionAnswered: activeQuestion != nil ? decisionMade : nil,
                                   focusAnswer: { goToEnd(animated: false) }, openImage: { viewing = $0 },
                                   viewportHeight: viewportHeight, heldAnchor: opening, revealPassage: { anchor, resting in
                        revealMeasuredPassage(anchor, resting: resting)
                        if presentation.find == nil {
                            // The anchor may now belong to a new passage view.
                            scroll.scrollTo(anchor, anchor: resting ?? openingAlignment(for: anchor))
                        }
                    })
                    Color.clear
                        // A failed turn's card has Retry where the floating
                        // Needs you button rests, so the card, and the turn's
                        // numbers when they show under it, end above the button.
                        .frame(height: 16 + (presentation.blocks.endsInRetryableFailure ? triageReach : 0))
                        .id(TranscriptPage.endID)
                        .accessibilityHidden(true)
                }
                .frame(maxWidth: measure, alignment: .leading)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, Metrics.pageMargin)
                // The list ends in its own margin, which is what the live
                // end is pinned by.
                .padding(.top, 16)
            }
            .scrollPosition($position)
        }
        .shortcutCommands([
            .find: { if presentation.find == nil { presentation.beginFind() } },
            .lineUp: { keyboardScroll(by: -1, page: false) }, .lineDown: { keyboardScroll(by: 1, page: false) },
            .pageUp: { keyboardScroll(by: -1, page: true) }, .pageDown: { keyboardScroll(by: 1, page: true) },
            .top: {
                opening = nil
                setHeadingHidden(false)
                presentation.leftEnd()
                position.scrollTo(edge: .top)
            },
            .bottom: { goToEnd(animated: false) }
        ])
        .onScrollTargetVisibilityChange(idType: String.self, threshold: 0.01) {
            visibleBlocks = $0.map(RowDivision.blockID(ofRow:))
        }
        .task(id: demand) { await presentation.hydrateVisible(demand) }
        // The transcript opens at its live end and stays there while the
        // person does: new content pushes the old up, not off the bottom.
        .defaultScrollAnchor(.bottom)
        // When reading back, opening a call grows the page below its title.
        .defaultScrollAnchor(presentation.isFollowing ? .bottom : .top, for: .sizeChanges)
        // A transcript shorter than the screen starts at the top, as a page
        // does.
        .defaultScrollAnchor(.top, for: .alignment)
        #if DEBUG
        .modifier(TranscriptMeasurement(presentation: presentation, topID: { topID }))
        #endif
    }

    /// The list, with everything that follows where the person is in it.
    private var scrollFollowed: some View {
        list
            .onScrollGeometryChange(for: TranscriptEndWatch.self, of: TranscriptEndWatch.init) { old, new in
                readingWindow.watch = new
                if phase == .interacting || phase == .decelerating,
                   !readingWindow.hidingHeadingKeepsEndAway(from: new) {
                    readingWindow.leavingEnd = true
                }
                // Reveal the title when the reader reaches either end, including
                // by coasting. A programmatic jump such as Find leaves it alone.
                if !headingMoving, phase == .interacting || phase == .decelerating {
                    if new.reachedEnd(from: old) || !new.hasContentAbove {
                        readingWindow.leavingEnd = false
                        setHeadingHidden(false)
                    } else if phase == .decelerating, readingWindow.leavingEnd,
                              readingWindow.hidingHeadingKeepsEndAway(from: new),
                              old.viewportHeight == new.viewportHeight,
                              new.scrolledBack(from: old) {
                        // A finger can lift while the reader is still too near
                        // the live end for the heading to hide, leaving the
                        // coast to carry them into history. No finger remains
                        // to give a direction, so getting clear makes room.
                        // The tick that gets clear may also measure a row or
                        // find the heading mid-change, so any later tick of
                        // the same coast will do.
                        readingWindow.leavingEnd = false
                        setHeadingHidden(true)
                    }
                }
                if viewportHeight != new.viewportHeight { viewportHeight = new.viewportHeight }
                if underHeading.wrappedValue != new.hasContentAbove { underHeading.wrappedValue = new.hasContentAbove }
                isAtEnd = new.atEnd
                if presentation.find != nil {
                    if phase == .interacting || phase == .decelerating { presentation.leftEnd() }
                    else if new.viewportHeight < old.viewportHeight, let opening, presentation.find?.selected?.anchor == opening { show(opening) }
                    return
                }
                if opening != nil {
                    // The place the transcript opened at is held while the
                    // list measures around it, and the end may pass through
                    // the screen meanwhile. That is not the person reading
                    // there: it neither forgets their place nor pins them.
                    if new.atEnd, opening == TranscriptList.approvalID {
                        presentation.reachedEnd()
                    } else if !new.atEnd {
                        presentation.leftEnd()
                    }
                    return
                }
                let motion: TranscriptEndWatch.Motion = switch phase {
                case .idle: .still
                case .interacting, .decelerating: .reader
                default: .other
                }
                switch readingWindow.follower.following(from: old, to: new, isFollowing: presentation.isFollowing, motion: motion) {
                case .follow: presentation.reachedEnd()
                case .leave: presentation.leftEnd()
                case .bringBackEnd:
                    presentation.reachedEnd()
                    pinToEnd()
                case .keep: break
                }
            }
            .onScrollGeometryChange(for: CGFloat.self, of: \.contentInsets.top) { _, inset in
                readingWindow.topInset = inset
            }
            .onScrollGeometryChange(for: Bool.self, of: Self.isNearTop) { _, near in
                nearTop = near
                if near { readOlder() }
            }
            .onScrollGeometryChange(for: CGFloat.self, of: \.contentSize.height) { _, _ in
                // Keep the live end in sight or hold the requested passage
                // as content grows and the list measures its rows.
                if let opening {
                    position.scrollTo(id: division.rowID(for: opening), anchor: openingAlignment(for: opening))
                } else if presentation.isFollowing, phase == .idle {
                    // A finger on the list is the person's: an older page
                    // landing while they drag never pulls them to the end.
                    pinToEnd()
                }
            }
            .onScrollPhaseChange { previous, phase in
                self.phase = phase
                if phase != .idle { readingWindow.follower.scrolls() }
                if phase == .interacting {
                    presentation.cancelBoardHit()
                    if readingWindow.scrollStart == nil { readingWindow.scrollStart = readingWindow.watch }
                }
                // Once the person scrolls, where they go is theirs.
                if phase == .interacting, opening != nil {
                    opening = nil
                    // A place that opened at the end is the end.
                    if isAtEnd { presentation.reachedEnd() }
                }
                guard phase == .idle else { return }
                let scrollStart = readingWindow.scrollStart
                readingWindow.scrollStart = nil
                readingWindow.leavingEnd = false
                // A drag slower than a pixel a frame never moves the list
                // far enough between two frames to count, so the scroll as
                // a whole is weighed when it ends.
                if !presentation.isFollowing, opening == nil, presentation.find == nil,
                   let scrollStart, let watch = readingWindow.watch, watch.reachedEnd(from: scrollStart) {
                    presentation.reachedEnd()
                    // The per-tick path reveals the heading on reaching the
                    // end; a drag too slow for it does so here.
                    if !headingMoving { setHeadingHidden(false) }
                }
                if presentation.isFollowing {
                    // A move to the end that came to rest short of it, on
                    // rows it had only guessed at, finishes the way.
                    if !isAtEnd { pinToEnd() }
                } else if previous == .animating, let selected = presentation.find?.selected {
                    // Find centers the passage. The neighboring row at the
                    // top of the screen is not the destination to restore.
                    presentation.settled(on: selected.anchor)
                } else if let top = topID {
                    // Where the person stops is where they are reading.
                    presentation.settled(on: top)
                }
            }
            .simultaneousGesture(
                DragGesture(minimumDistance: 0)
                    .updating($revealedTime) { value, reveal, _ in
                        let pull = -value.translation.width
                        reveal = pull > max(12, abs(value.translation.height)) ? pull : 0
                    }
                    .onChanged(headingFollowsFinger)
            )
            .environment(\.transcriptTimeReveal, sidewaysScrolling ? 0 : revealedTime)
            .onPreferenceChange(SidewaysScrolling.self) { sidewaysScrolling = $0 }
    }

    private var followed: some View {
        scrollFollowed
            .onChange(of: textSize) { restoreReadingPlace() }
            .onChange(of: codeSize) { restoreReadingPlace() }
            .onChange(of: textScale) { restoreReadingPlace() }
            .onChange(of: codeScale) { restoreReadingPlace() }
            .onChange(of: comfortableSpacing) { restoreReadingPlace() }
            .onChange(of: presentation.arrangedVerbosity) { previous, _ in
                if previous != nil { restoreReadingPlace() }
            }
            .onChange(of: presentation.blocks.first?.id) {
                // A page arrived and the top is still close: the one before
                // it is wanted too.
                if nearTop { readOlder() }
            }
            .onChange(of: presentation.find?.selected) { previous, found in
                if let found { show(found.anchor) }
                else if let previous, opening == previous.anchor { opening = nil }
            }
            .onChange(of: presentation.find != nil) { _, searching in
                if !searching, opening != TranscriptList.approvalID, opening != TranscriptPage.questionID {
                    opening = nil
                    restoreReadingPlace()
                }
            }
            .onChange(of: presentation.resultReveals) {
                if let found = presentation.find?.selected { show(found.anchor) }
            }
            .onChange(of: presentation.boardHitReveals) {
                showBoardHit()
            }
            .onChange(of: presentation.showingLocatedHistory) { _, showing in
                if !showing, opening != TranscriptList.approvalID, opening != TranscriptPage.questionID {
                    opening = nil
                    restoreReadingPlace()
                }
            }
            .onChange(of: presentation.sends) {
                // The person sent something: they see it go, and follow
                // what comes after it.
                goToEnd(animated: false)
            }
            .onAppear {
                presentation.rowsWillChange = Self.lettingGo(of: $opening, at: $position)
                // Back reveals the same scroll view. Its reading position
                // belongs to the person unless they were following the end.
                if opening == nil, presentation.isFollowing { pinToEnd() }
                headingHidden.wrappedValue = false
                if stopReading == nil { stopReading = scope.thread.olderPages.activate(Self.reader) }
            }
            .onDisappear {
                // Find owns its paging demand while its results cover this
                // reader. Closing Find or leaving the session releases it.
                stopReading?()
                stopReading = nil
            }
    }

    /// A tap that changes the rows is the reader's, as a scroll is, and lets
    /// go of the place held for them. A card keeps its hold: deciding it is
    /// what takes the reader back to the live end.
    private static func lettingGo(of opening: Binding<String?>, at position: Binding<ScrollPosition>) -> () -> Void {
        {
            guard let held = opening.wrappedValue, held != TranscriptList.approvalID,
                  held != TranscriptPage.questionID else { return }
            opening.wrappedValue = nil
            // The position still names the held row. The scroll view would
            // keep that row still as the rows change, and move the one the
            // reader tapped.
            position.wrappedValue = ScrollPosition(idType: String.self)
        }
    }

    private func revealMeasuredPassage(_ anchor: String, resting: UnitPoint?) {
        matchRest = resting.map { (anchor: anchor, finding: presentation.find != nil, point: $0) }
        if presentation.find != nil { show(anchor) }
        else if let resting { position.scrollTo(id: anchor, anchor: resting) }
        else { showBoardHit() }
    }

    private func showBoardHit() {
        guard let anchor = presentation.boardHitScrollID else { return }
        opening = anchor
        position.scrollTo(id: division.rowID(for: anchor), anchor: openingAlignment(for: anchor))
    }

    private func openingAlignment(for anchor: String) -> UnitPoint {
        if let matchRest, matchRest.anchor == anchor, matchRest.finding == (presentation.find != nil) {
            return matchRest.point
        }
        if presentation.find?.selected?.anchor == anchor
            || (presentation.boardHitAnchor != nil && presentation.readingPassage?.anchor == anchor) {
            return .center
        }
        return .top
    }

    /// A new line measure moves content above the reader. Hold the settled
    /// block through the lazy list’s estimates, just as when opening there.
    private func restoreReadingPlace() {
        if let block = opening ?? (presentation.isFollowing ? nil : presentation.startBlockID) {
            opening = block
            position.scrollTo(id: division.rowID(for: block), anchor: openingAlignment(for: block))
        } else if presentation.isFollowing {
            pinToEnd()
        }
    }

    /// Finger velocity still gives the reading direction while a title animation
    /// or an older page arriving above the reader moves the content underneath.
    private func headingFollowsFinger(_ value: DragGesture.Value) {
        guard phase == .interacting || phase == .decelerating else { return }
        // The latest message and the top of what is loaded keep the heading.
        guard !isAtEnd, readingWindow.top > 0.5 else { return }
        guard let hidden = desiredHeadingHidden(forFingerVelocity: value.velocity) else { return }
        if hidden, let watch = readingWindow.watch, !readingWindow.hidingHeadingKeepsEndAway(from: watch) { return }
        setHeadingHidden(hidden)
    }

    private func setHeadingHidden(_ hidden: Bool) {
        guard headingHidden.wrappedValue != hidden else { return }
        headingMoving = true
        withAnimation(reduceMotion ? nil : .easeOut(duration: 0.2), completionCriteria: .removed) {
            headingHidden.wrappedValue = hidden
        } completion: {
            // A reversal may already have started the opposite animation.
            if headingHidden.wrappedValue == hidden { headingMoving = false }
        }
    }

    /// Within a screen and a half of the top of what is loaded.
    private static func isNearTop(_ geometry: ScrollGeometry) -> Bool {
        geometry.visibleRect.minY < geometry.containerSize.height * 1.5
    }

    /// Puts the end of the list at the bottom of the screen. The end is a
    /// row of the list, so the scroll view goes to something it has built
    /// and measured. The bottom edge of a lazy list is only where the list
    /// guesses its unbuilt rows end, and a guess that changes can leave the
    /// screen below the last row.
    private func pinToEnd() {
        position.scrollTo(id: TranscriptPage.endID, anchor: .bottom)
    }

    private func keyboardScroll(by direction: CGFloat, page: Bool) {
        let line = bodyFont.lineHeight
        let destination = max(0, readingWindow.top + direction * (page ? max(line, (viewportHeight ?? 0) - line) : line))
        opening = nil
        presentation.leftEnd()
        setHeadingHidden(direction < 0 && destination < readingWindow.top - 0.5)
        position.scrollTo(y: destination)
    }

    /// Takes the person to the live end, where they follow what arrives from
    /// now on. They are following from the start of the move, so rows the
    /// list measures on the way, or a reply that grows meanwhile, keep the
    /// end coming back to them rather than leaving them short of it.
    private func goToEnd(animated: Bool) {
        presentation.leaveLocatedHistory()
        opening = nil
        presentation.reachedEnd()
        setHeadingHidden(false)
        withAnimation(animated && !reduceMotion ? .default : nil) { pinToEnd() }
    }

    private func showApproval() {
        if presentation.find != nil { presentation.endFind() }
        presentation.leaveLocatedHistory()
        scrollToApproval()
    }

    private func scrollToApproval() {
        presentation.cancelBoardHit()
        presentation.leftEnd()
        setHeadingHidden(false)
        opening = TranscriptList.approvalID
        // The scroll view clamps to the content end when the whole card fits.
        // A taller card starts with its operation and scope in view.
        withAnimation(reduceMotion ? nil : .default) {
            position.scrollTo(id: TranscriptList.approvalID, anchor: .top)
        }
    }

    /// Reveals a question the same way the approval card is revealed.
    private func showQuestion() {
        presentation.leftEnd()
        setHeadingHidden(false)
        opening = TranscriptPage.questionID
        withAnimation(reduceMotion ? nil : .default) {
            position.scrollTo(id: TranscriptPage.questionID, anchor: .top)
        }
    }

    /// Brings the match Find is on to the middle of the screen.
    private func show(_ blockID: String) {
        // The person asked to go there, so the end no longer holds them,
        // even when Reduce Motion makes the move a still jump.
        opening = blockID
        presentation.leftEnd()
        presentation.settled(on: blockID)
        withAnimation(reduceMotion ? nil : .default) {
            position.scrollTo(id: division.rowID(for: blockID), anchor: openingAlignment(for: blockID))
        }
    }

    /// The name this view asks for older pages under.
    private static let reader = "reader"

    /// Asks for the page before the oldest one loaded. The paging model
    /// joins a read in flight, paces its own retries and stops at the
    /// beginning, so asking again costs nothing.
    private func readOlder() {
        guard !presentation.isSeekingBoardHit, !presentation.showingLocatedHistory,
              let model = scope.thread.model, model.olderFrontier != .none else { return }
        scope.thread.olderPages.request(Self.reader)
    }
}

private extension TranscriptEndWatch {
    init(_ geometry: ScrollGeometry) {
        // The visible rect runs under the bars once the scroll view
        // extends beneath them; their heights are its content insets.
        self.init(readableTop: geometry.visibleRect.minY + geometry.contentInsets.top,
                  viewportHeight: geometry.visibleRect.height - geometry.contentInsets.top - geometry.contentInsets.bottom,
                  contentHeight: geometry.contentSize.height)
    }
}

/// Which way a vertical finger drag says the heading should go: hiding
/// while the finger moves down into older messages, showing while it moves
/// up toward newer ones, and no change for a stationary or sideways touch.
func desiredHeadingHidden(forFingerVelocity velocity: CGSize) -> Bool? {
    guard abs(velocity.height) > abs(velocity.width) else { return nil }
    return velocity.height > 0
}

/// The transcript's blocks, in one lazy stack. A view of its own, so that a
/// block coming or going draws this list again and not the page around it.
private struct TranscriptList: View {
    let scope: SessionScope
    let presentation: TranscriptPresentation
    let shelf: TranscriptImageShelf
    /// The page's, so that it scrolls to the rows this list draws.
    let division: RowDivision
    let approvalDecided: (() -> Void)?
    /// Told how much of the approval card the reader can see.
    let approvalSighted: (CardSight) -> Void
    let questionAnswered: (() -> Void)?
    let focusAnswer: () -> Void
    let openImage: (AttachmentImage) -> Void
    let viewportHeight: CGFloat?
    /// The target the transcript holds in place until the person scrolls.
    /// Unless it is a card, opening or folding something, or Show more, lets
    /// go of it too.
    let heldAnchor: String?
    /// Shows a passage; a match Find left comes with the point its block and
    /// the page share at rest.
    let revealPassage: (String, UnitPoint?) -> Void
    @FocusState private var questionFocused: Bool
    /// A short source can wrap past the readable viewport at large sizes.
    @State private var measuredInline: MeasuredPassage?
    @Environment(\.readingBodyFont) private var bodyFont
    @Environment(\.comfortableSpacing) private var comfortableSpacing
    @Environment(\.markdownLinks) private var links
    /// A passage Find shows inside an open action group stands past it.
    private let column = MarkColumn()

    /// The block a match is marked in, as drawn: its height, and how far
    /// down it the match's line ends.
    private struct MeasuredPassage: Equatable {
        let anchor: String
        let height: CGFloat
        let line: CGFloat?
    }

    /// What decides where the page rests on a passage. `resting` is the point
    /// its block shares with the room, where the block is taller than that.
    private struct PassageLayout: Equatable {
        let anchor: String
        let finding: Bool
        let standsApart: Bool
        var resting: CGFloat?
        var room: CGFloat?
    }

    static let approvalID = "transcript.activeApproval"

    /// The match Find is on, or the one kept once it closes.
    private var shownPassage: TranscriptMatch? {
        if let find = presentation.find { return find.selected }
        return presentation.readingPassage
    }

    private var activePassageAnchor: String? {
        guard presentation.find != nil || presentation.boardHitAnchor != nil else { return nil }
        return shownPassage?.anchor
    }

    var body: some View {
        let find = presentation.find
        let words = find?.query.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let selected = shownPassage
        let blocks = presentation.blocks
        let selectedIndex = selected.flatMap { match in blocks.firstIndex { $0.id == match.id.block } }
        let measuresInline = activePassageAnchor != nil
        // A reply's Markdown blocks are consecutive. While navigating, its
        // one clock belongs to the match instead of the first block.
        let displayed = { (block: TranscriptBlock) -> TranscriptBlock in
            guard measuresInline, let index = selectedIndex, case .prose(let reply) = blocks[index].content,
                  reply.index > 0, block.rowKey == blocks[index].rowKey else { return block }
            var result = block
            result.timestamp = block.id == blocks[index].id ? blocks[index - reply.index].timestamp : nil
            return result
        }
        let inline = selectedIndex.flatMap { index in
            selected.flatMap { match in
                let block = displayed(blocks[index])
                // The match Find left is marked in its block, however long.
                return !measuresInline || block.searchText.count <= 480
                    ? inlinePassage(block, match: match, words: words) : nil
            }
        }
        let measured = measuredInline?.anchor == selected?.anchor ? measuredInline : nil
        let standsApart = inline != nil && measuresInline
            && PassagePlacement.standsApart(blockHeight: measured?.height, room: viewportHeight)
        // Code is one piece while Find is open too.
        let restsByLine = !measuresInline && inline != nil || selectedIndex.map { blocks[$0].isCode } == true
        let layout = passageLayout(of: selected, standsApart: standsApart, measured: restsByLine ? measured : nil)
        let runs = division.divide(blocks, at: selectedIndex)
        LazyVStack(alignment: .leading, spacing: 0) {
            ForEach(runs.above) { block in row(displayed(block), words: words) }
            if let selected, let index = selectedIndex {
                matchedRow(displayed(blocks[index]), match: selected, words: words, finding: find != nil,
                           inline: inline, useExactAnchor: standsApart, navigating: measuresInline)
            } else if let block = runs.match {
                row(block, words: words)
            }
            ForEach(runs.below, id: \.rowIDBelowMatch) { block in
                row(block, words: words, anchor: block.rowIDBelowMatch)
            }
            if let approvalDecided, !presentation.showingLocatedHistory {
                TranscriptApproval(approvals: scope.approvals, decided: approvalDecided, sighted: approvalSighted)
                    // Outermost, so a scroll to the card finds it while the
                    // stack has not made it.
                    .id(Self.approvalID)
            }
            // Keep the card in the same stack as the rows above it: a lazy
            // stack can revise its height estimate while the card scrolls.
            if let questionAnswered {
                QuestionDock(scope: scope, room: viewportHeight, answered: questionAnswered)
                    .focused($questionFocused)
                    .preference(key: FieldTyping.self, value: questionFocused)
                    .onChange(of: questionFocused) { _, focused in
                        // Release the opening hold on the prompt so the
                        // answer and Send rise with the keyboard.
                        if focused { focusAnswer() }
                    }
                    .id(TranscriptPage.questionID)
            }
        }
        .multilineTextAlignment(.leading)
        .scrollTargetLayout()
        // A passage apart from its block goes back into it to be measured
        // anew. One marked in its block measures itself.
        .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { _ in
            if standsApart { measuredInline = nil }
        }
        .onChange(of: bodyFont.pointSize) { if standsApart { measuredInline = nil } }
        .onChange(of: comfortableSpacing) { if standsApart { measuredInline = nil } }
        .task(id: layout) {
            guard let layout, layout.standsApart || layout.resting != nil else { return }
            await Task.yield()
            guard !Task.isCancelled, shownPassage?.anchor == layout.anchor else { return }
            revealPassage(layout.anchor, layout.resting.map { UnitPoint(x: 0.5, y: $0) })
        }
    }

    /// How the page rests on `match`; nil once the reader has scrolled or
    /// changed the rows after Find left it. A block `measured` for it rests by
    /// the match's line, in the room the bars and the keyboard leave, until
    /// the reader does either.
    private func passageLayout(
        of match: TranscriptMatch?, standsApart: Bool, measured: MeasuredPassage?
    ) -> PassageLayout? {
        guard let match else { return nil }
        var layout = PassageLayout(anchor: match.anchor, finding: presentation.find != nil, standsApart: standsApart)
        guard match.anchor == heldAnchor else { return activePassageAnchor == nil ? nil : layout }
        if let measured, let line = measured.line, let viewportHeight,
           let resting = PassagePlacement.resting(line: line, blockHeight: measured.height, room: viewportHeight) {
            layout.resting = resting
            layout.room = viewportHeight
        }
        return layout
    }

    private func row(_ block: TranscriptBlock, words: String, anchor: String? = nil, showsTime: Bool = true) -> some View {
        var source = block
        if !showsTime { source.timestamp = nil }
        return TranscriptBlockView(block: source, isFound: false, findWords: words, scope: scope, shelf: shelf, openImage: openImage)
            .equatable()
            .id(anchor ?? block.id)
    }

    @ViewBuilder private func matchedRow(
        _ block: TranscriptBlock, match: TranscriptMatch, words: String, finding: Bool,
        inline: TranscriptBlockView?, useExactAnchor: Bool, navigating: Bool
    ) -> some View {
        let passage = FindPassage(result: match, includesContext: !useExactAnchor, isCurrent: true, words: words)
            .frame(maxWidth: .infinity, alignment: .leading)
        let time = TranscriptTime(timestamp: navigating ? block.timestamp : nil)
        if block.isCode {
            measuring(CodeMatchRow(block: block, match: match, words: words, navigating: navigating,
                                   scope: scope, shelf: shelf, openImage: openImage), match: match)
                .id(match.anchor)
        } else if let inline, !useExactAnchor {
            measuring(inline.equatable(), match: match)
                .id(match.anchor)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("find.passage")
        } else if navigating, (useExactAnchor || block.searchText.count > 480),
                  let splitStyle = splitStyle(for: block, finding: finding),
                  let parts = match.surroundingText(in: block.searchText) {
            let before = String(parts.before) + (useExactAnchor ? match.before : "")
            let after = (useExactAnchor ? match.after : "") + String(parts.after)
            if !before.isEmpty {
                fragment(before, style: splitStyle, words: words).id(block.id)
            }
            passage
                .modifier(time)
                .modifier(splitStyle)
                .padding(.vertical, 6)
                .id(match.anchor)
            if !after.isEmpty { fragment(after, style: splitStyle, words: words).id(match.afterAnchor) }
        } else if match.noticeFragment != nil,
                  case .row(let row, _) = block.content, case .notice(let notice) = row.content,
                  notice.notifications != nil {
            NotificationFindRows(
                block: block, match: match, words: words, navigating: navigating,
                includesContext: !useExactAnchor, scope: scope, shelf: shelf, openImage: openImage)
        } else {
            // Find needs a distinct identity here or the lazy stack can reuse
            // the folded row from the ordinary list instead of showing the match.
            row(block, words: words, anchor: finding ? match.sourceAnchor : nil, showsTime: !navigating)
            // The two branches stay apart because `time` sits in a different
            // place in each. A member's passage takes it after its padding and
            // rail, so a time-reveal pull slides the rail with the words.
            // Any other passage takes it before its padding, so its clock
            // stands level with its first line.
            if block.memberOf != nil {
                // Under a member of an open action group, the passage stands
                // on the members' words' edge, and the line that joins them
                // runs on beside it to the member after it.
                passage
                    .textStyle(.message)
                    .padding(.vertical, 8)
                    .padding(.leading, column.width)
                    .background(alignment: .topLeading) {
                        if !block.isLastMember { GroupRail(above: 0, hasMark: false, continues: true) }
                    }
                    .modifier(time)
                    .id(match.anchor)
            } else {
                passage
                    .modifier(time)
                    .textStyle(.message)
                    .padding(.vertical, 8)
                    .id(match.anchor)
            }
        }
    }

    /// `row`, which reports the `PassageLine` of `match`, measured as it is drawn.
    private func measuring(_ row: some View, match: TranscriptMatch) -> some View {
        row.backgroundPreferenceValue(PassageLine.self) { line in
            GeometryReader { proxy in
                let measured = MeasuredPassage(
                    anchor: match.anchor, height: proxy.size.height, line: line.map { proxy[$0].maxY })
                Color.clear.onChange(of: measured, initial: true) { measuredInline = measured }
            }
        }
    }

    private func inlinePassage(_ block: TranscriptBlock, match: TranscriptMatch, words: String) -> TranscriptBlockView? {
        switch block.content {
        case .prose(let reply):
            if let marked = reply.row?.marking(match, among: words) {
                return TranscriptBlockView(block: block, isFound: true, findWords: words, matchedProse: marked,
                                           scope: scope, shelf: shelf, openImage: openImage)
            }
            return nil
        case .row(let row, _):
            guard case .user(let message) = row.content else { return nil }
            let rendered = MarkdownLinks.inline(message.text, tracksSource: true)
            guard match.inlineRange(in: rendered, markdownSource: message.text) != nil else { return nil }
            return TranscriptBlockView(block: block, isFound: true, findWords: words,
                                       keptMatch: presentation.find == nil ? match : nil,
                                       scope: scope, shelf: shelf, openImage: openImage)
        default: return nil
        }
    }

    private func splitStyle(for block: TranscriptBlock, finding: Bool) -> PassageStyle? {
        switch block.content {
        case .prose(let reply):
            switch reply.row?.content {
            case .paragraph(let text): return canSplit(text) ? .prose : nil
            default: return finding ? .prose : nil
            }
        case .row(let row, _):
            guard case .user(let message) = row.content, message.files.isEmpty, !message.steered else { return nil }
            let rendered = MarkdownLinks.inline(message.text)
            guard rendered.characters.elementsEqual(message.text), canSplit(rendered) else { return nil }
            return .message
        default:
            return nil
        }
    }

    private func canSplit(_ text: AttributedString) -> Bool {
        // Verbatim fragments cannot keep the original row's links or inline styling.
        links(text).runs.allSatisfy { $0.link == nil && $0.inlinePresentationIntent == nil }
    }

    private func fragment(_ text: String, style: PassageStyle, words: String) -> some View {
        let plain = AttributedString(text)
        return Text(words.isEmpty ? plain : plain.marking(words))
            .modifier(style)
            .foregroundStyle(Theme.ink)
            .textSelection(.enabled)
            .modifier(TranscriptTime(timestamp: nil))
    }

    private enum PassageStyle: ViewModifier {
        case prose, message

        func body(content: Content) -> some View {
            switch self {
            case .prose: content.textStyle(.prose)
            case .message: content.textStyle(.message)
            }
        }
    }
}

/// The notification fragment Find is on and its passage, split around the
/// match so the passage itself is a direct scroll target in the transcript's
/// lazy stack. Each piece keeps its fragment's fold control and order; a tall
/// batch would otherwise center its middle and leave the match off screen.
struct NotificationFindRows: View {
    let block: TranscriptBlock
    let match: TranscriptMatch
    let words: String
    let navigating: Bool
    let includesContext: Bool
    let scope: SessionScope
    let shelf: TranscriptImageShelf
    let openImage: (AttachmentImage) -> Void

    @ViewBuilder var body: some View {
        if case .row(let row, _) = block.content, case .notice(let notice) = row.content,
           let fragments = notice.notifications, let index = match.noticeFragment {
            let firstTime = navigating ? nil : block.timestamp
            if index > 0 {
                notificationPiece(0..<index, timestamp: firstTime)
                    .id(block.id)
            }
            notificationPiece(index..<(index + 1), timestamp: index > 0 ? nil : firstTime)
                .id(match.sourceAnchor)
            FindPassage(result: match, includesContext: includesContext, isCurrent: true, words: words)
                .frame(maxWidth: .infinity, alignment: .leading)
                .modifier(TranscriptTime(timestamp: navigating ? block.timestamp : nil))
                .textStyle(.message)
                .padding(.vertical, 8)
                .id(match.anchor)
            if index + 1 < fragments.count {
                notificationPiece((index + 1)..<fragments.count, timestamp: nil)
                    .id(match.afterAnchor)
            }
        }
    }

    private func notificationPiece(_ range: Range<Int>, timestamp: Date?) -> some View {
        var source = block
        source.timestamp = timestamp
        return TranscriptBlockView(
            block: source, isFound: false, findWords: words, noticeFragmentRange: range,
            scope: scope, shelf: shelf, openImage: openImage)
            .equatable()
    }
}

private struct AdaptiveLabelStyle: LabelStyle {
    let iconOnly: Bool

    func makeBody(configuration: Configuration) -> some View {
        if iconOnly {
            Label(configuration).labelStyle(.iconOnly)
        } else {
            Label(configuration)
        }
    }
}

/// The way back to the live end, offered while the person reads elsewhere.
/// It says so when something arrived there since they left.
///
/// It floats over the transcript and takes no room, so its coming and going
/// never moves the end of the readable screen. A view of its own, so coming
/// and going draws nothing of the transcript again.
private struct JumpToLatest: View {
    let presentation: TranscriptPresentation
    /// The last of the transcript is on screen.
    let endInSight: Bool
    let hasApproval: Bool
    /// Any of the approval card is on screen.
    let approvalInSight: Bool
    /// Any of the question's card is on screen.
    let questionInSight: Bool
    let action: () -> Void

    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        let findingOrReadingHistory = presentation.find != nil || presentation.showingLocatedHistory
        let away = !presentation.isFollowing && !endInSight
        // A card on screen, approval or question, needs no way to it, and
        // the control would sit over its buttons.
        let shown = hasApproval ? !approvalInSight && (findingOrReadingHistory || away) : away && !questionInSight
        ZStack {
            if shown {
                control
                    .transition(.opacity)
            }
        }
        .padding(.bottom, ConversationDock.floatingClearance)
        .animation(reduceMotion ? nil : .default, value: shown)
    }

    @ViewBuilder
    private var control: some View {
        if hasApproval || presentation.hasNewBelow {
            Button(action: action) {
                Label {
                    if hasApproval {
                        Text("Review approval", comment: "Button that jumps from history to the pending approval in the live transcript.")
                    } else {
                        Text("New below", comment: "Button over a transcript scrolled away from its end: something new arrived there. Tapping scrolls to it.")
                    }
                } icon: {
                    Image(systemName: "arrow.down")
                }
                // At accessibility sizes the words would cover the card's
                // own buttons: the arrow alone stays, labelled for VoiceOver.
                .labelStyle(AdaptiveLabelStyle(iconOnly: dynamicTypeSize.isAccessibilitySize))
                .textStyle(.state)
                .foregroundStyle(Theme.ink)
                .padding(.horizontal, dynamicTypeSize.isAccessibilitySize ? 0 : 16)
                .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                .contentShape(Capsule())
            }
            .buttonStyle(.plain)
            .glassEffect(.regular.interactive(), in: Capsule())
            .accessibilityIdentifier(hasApproval ? "transcript.jumpToApproval" : "transcript.newBelow")
        } else {
            GlassIconButton("Jump to latest", systemImage: "arrow.down", action: action)
                .accessibilityIdentifier("transcript.jumpToLatest")
        }
    }
}
