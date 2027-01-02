import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The live transcript shows one request at a time in the hub's order.
struct TranscriptApproval: View {
    let approvals: ApprovalStore
    let decided: () -> Void
    /// Told how much of the card the reader can see.
    let sighted: (CardSight) -> Void

    var body: some View {
        let pending = approvals.pending
        if let request = pending.first {
            ApprovalCard(
                request: request,
                waiting: pending.count - 1,
                busy: approvals.inFlight != nil || approvals.refreshing,
                unconfirmed: approvals.unconfirmed,
                skip: SkipDecision { $0.approvals === approvals },
                decide: { approve in decide(request, approve: approve) }
            )
            .onGeometryChange(for: CardSight.self) { proxy in
                proxy.bounds(of: .scrollView).map {
                    CardSight(card: CGRect(origin: .zero, size: proxy.size), in: $0)
                } ?? CardSight()
            } action: { sighted($0) }
            .onDisappear { sighted(CardSight()) }
            // Outside the measurement: the space above the card is not the card.
            .padding(.top, 12)
        }
    }

    private func decide(_ request: SandboxEscalationRequested, approve: Bool) {
        Task {
            // The store sends it only if this card is still the pending
            // entry and nothing else is in flight.
            await approvals.resolve(request, approve: approve)
            let gone = !approvals.pending.contains { $0.escalationId == request.escalationId }
            if gone, !approvals.unconfirmed { decided() }
        }
    }
}

private struct ApprovalCard: View {
    let request: SandboxEscalationRequested
    /// How many more approvals wait behind this one.
    let waiting: Int
    let busy: Bool
    let unconfirmed: Bool
    let skip: SkipDecision
    let decide: (Bool) -> Void

    var body: some View {
        let words = ApprovalWords(request)
        VStack(alignment: .leading, spacing: Space.s) {
            DockCardHeader(
                signal: .needsYou, state: Text("Approval needed", comment: "State word: the session waits on an approval.")
            ) {
                if waiting > 0 {
                    Text("\(waiting) more waiting", comment: "On an approval: how many more approvals wait behind it.")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkTertiary)
                }
            }
            ApprovalDetail(words: words)
                .accessibilityIdentifier("transcript.approval.details")
            status
            ApprovalButtons(words: words, busy: busy, skip: skip, decide: decide)
        }
        .padding(16)
        .dockCardSurface()
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.approval")
    }

    @ViewBuilder private var status: some View {
        if unconfirmed {
            Text(
                "Couldn't confirm that decision. Checking with the hub.",
                comment: "On an approval: the decision was sent and no answer came back; the app is re-reading the session.")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
        } else if busy {
            AfterAMoment {
                Text("Sending your decision", comment: "On an approval, while the decision is on its way to the hub.")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
    }
}

/// What the approval is for, as one block VoiceOver reads in one go.
private struct ApprovalDetail: View {
    let words: ApprovalWords

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            words.wants
                .textStyle(.rowTitle)
                .foregroundStyle(Theme.ink)
                .accessibilityIdentifier("transcript.approval.operation")
            VStack(alignment: .leading, spacing: 2) {
                if let tool = words.tool {
                    Text(verbatim: tool)
                        .textStyle(.code)
                        .foregroundStyle(Theme.inkTertiary)
                }
                if let target = words.target {
                    Text(verbatim: target)
                        .textStyle(.code)
                        .foregroundStyle(Theme.ink)
                        .accessibilityIdentifier("transcript.approval.target")
                }
                if let requestedAs = words.requestedAs {
                    Text(
                        "requested as \(Text(verbatim: requestedAs))",
                        comment: "On an approval: the path as the agent spelled it, when it differs from where it leads.")
                        .textStyle(.code)
                        .foregroundStyle(Theme.inkTertiary)
                }
            }
            words.scope
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
    }
}

private struct ApprovalButtons: View {
    let words: ApprovalWords
    let busy: Bool
    let skip: SkipDecision
    let decide: (Bool) -> Void
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        // Side by side at the trailing edge, under the thumb; one above the
        // other when they do not fit, and always at the accessibility sizes,
        // where each takes the card's width.
        Group {
            if dynamicTypeSize.isAccessibilitySize {
                stacked
            } else {
                ViewThatFits(in: .horizontal) {
                    HStack(spacing: 10) {
                        skip
                        Spacer(minLength: 0)
                        deny
                        allow
                    }
                    stacked
                }
            }
        }
        .disabled(busy)
    }

    private var stacked: some View {
        VStack(alignment: .trailing, spacing: 10) {
            allow
            deny
            skip
        }
        .frame(maxWidth: .infinity, alignment: .trailing)
    }

    /// How wide a button's words may spread, and the button with them; nil
    /// hugs the words.
    private var labelWidth: CGFloat? { dynamicTypeSize.isAccessibilitySize ? .infinity : nil }

    private var allow: some View {
        Button {
            decide(true)
        } label: {
            Text("Allow once", comment: "Button that approves one requested operation.")
                .frame(maxWidth: labelWidth)
        }
        .buttonStyle(.ink)
        .accessibilityHint(words.grant)
        .accessibilityIdentifier("transcript.approval.allow")
    }

    private var deny: some View {
        Button {
            decide(false)
        } label: {
            Text("Deny", comment: "Button that refuses what the session asked to do.")
                .frame(maxWidth: labelWidth)
        }
        .buttonStyle(.quiet)
        .accessibilityIdentifier("transcript.approval.deny")
    }
}

/// The operation and scope the approval grants.
private struct ApprovalWords {
    var wants: Text
    var tool: String?
    /// Where Allow reaches, or the command it runs; nil when the hub could
    /// not name it. A path breaks only after a slash.
    var target: String?
    var requestedAs: String?
    var scope: Text
    /// What Allow grants, for VoiceOver's hint.
    var grant: Text

    // Wire values of SandboxEscalationRequested. Go writes them inline:
    // the tools in agent/session_notifications.go (escalatableTools), the
    // path floor there too, the kinds in agent/sandbox/escalation.go, and
    // the mode names in agent/sandbox/policy.go (modeNames).
    private static let readTool = "read_file"
    private static let editTool = "edit_file"
    private static let writeTool = "write_file"
    private static let unnamedPath = "<denied>"
    private static let shellKind = "shell"
    private static let readOnlyMode = "read-only"

    init(_ request: SandboxEscalationRequested) {
        let named = !request.deniedPath.isEmpty && request.deniedPath != Self.unnamedPath
        let readOnly = request.mode == Self.readOnlyMode
        if request.kind == Self.shellKind, !request.command.isEmpty {
            wants = Text("Run this blocked command?", comment: "What an approval is for.")
            target = request.command
            grant = Text("Allows one run of this command.", comment: "On an approval: how far the permission goes.")
        } else {
            switch request.tool {
            case Self.readTool:
                wants = Text("Read a file outside this project?", comment: "What an approval is for.")
                grant = Text("Allows one read of this file.", comment: "On an approval: how far the permission goes.")
            case Self.editTool:
                wants = readOnly
                    ? Text("Edit a file in this read-only session?", comment: "What an approval is for, in a read-only session.")
                    : Text("Edit a file outside this project?", comment: "What an approval is for.")
                grant = Text("Allows one edit to this file.", comment: "On an approval: how far the permission goes.")
            case Self.writeTool:
                wants = readOnly
                    ? Text("Write a file in this read-only session?", comment: "What an approval is for, in a read-only session.")
                    : Text("Write a file outside this project?", comment: "What an approval is for.")
                grant = Text("Allows one write to this file.", comment: "On an approval: how far the permission goes.")
            default:
                wants = Text("Allow this blocked operation?", comment: "What an approval is for when the tool is unknown.")
                grant = Text("Allows this operation once.", comment: "On an approval: how far the permission goes.")
                if !request.tool.isEmpty { tool = request.tool }
            }
            target = named ? Self.breakingAfterSlashes(request.deniedPath) : nil
            if named, !request.requestedPath.isEmpty, request.requestedPath != request.deniedPath {
                requestedAs = Self.breakingAfterSlashes(request.requestedPath)
            }
        }
        scope = request.partiallyRan
            ? Text("\(grant) Part of this may already have run.", comment: "On an approval: how far the permission goes and whether part already ran.")
            : grant
    }

    /// The path with a place to break after each slash, so a long path
    /// wraps between its parts and never inside a name.
    private static func breakingAfterSlashes(_ path: String) -> String {
        path.replacingOccurrences(of: "/", with: "/\u{200B}")
    }
}
