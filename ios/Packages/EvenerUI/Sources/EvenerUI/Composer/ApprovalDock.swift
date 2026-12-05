import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The approval the session waits on: what wants to run, and on what.
/// Approvals take the dock one at a time, in the order the hub raised them;
/// `ApprovalDockActions`, which the dock keeps in sight below the part that
/// scrolls, holds Allow and Deny.
struct ApprovalDock: View {
    let scope: SessionScope

    var body: some View {
        let approvals = scope.approvals
        let pending = approvals.pending
        if let request = pending.first {
            ApprovalCard(
                request: request,
                waiting: pending.count - 1,
                busy: approvals.inFlight != nil || approvals.refreshing,
                unconfirmed: approvals.unconfirmed
            )
            // What Allow and Deny decide starts in sight, whatever else the
            // dock holds above it and however the room changes.
            .keptInDockSight("dock.approval.card", while: true, anchor: .top)
        }
    }
}

/// Allow and Deny for the approval on show. The dock keeps them out of the
/// part that scrolls, so they can be reached whatever the room, with the
/// keyboard up as well.
struct ApprovalDockActions: View {
    let scope: SessionScope
    /// The person decided, and the hub confirmed it.
    let decided: () -> Void

    var body: some View {
        let approvals = scope.approvals
        if let request = approvals.pending.first {
            ApprovalButtons(
                words: ApprovalWords(request),
                busy: approvals.inFlight != nil || approvals.refreshing,
                decide: { approve in decide(request, approve: approve) }
            )
            .dockDecisionSurface()
            // A decision the hub never answered is settled by reading the
            // session again, here, so there is nothing for the person to
            // press.
            .task(id: approvals.unconfirmed) {
                var failures = 0
                while approvals.unconfirmed, !Task.isCancelled {
                    await approvals.refresh()
                    guard approvals.unconfirmed else { return }
                    failures += 1
                    try? await Task.sleep(for: RetryBackoff.delay(afterFailures: failures))
                }
            }
        }
    }

    private func decide(_ request: SandboxEscalationRequested, approve: Bool) {
        let approvals = scope.approvals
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

    var body: some View {
        let words = ApprovalWords(request)
        VStack(alignment: .leading, spacing: 12) {
            DockCardHeader(
                signal: .needsYou, state: Text("Approval", comment: "State word: the session waits on an approval.")
            ) {
                if waiting > 0 {
                    Text("\(waiting) more waiting", comment: "On an approval: how many more approvals wait behind it.")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkTertiary)
                }
            }
            ApprovalDetail(words: words)
            status
        }
        .padding(16)
        .dockCardSurface(.details)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("dock.approval")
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
            VStack(alignment: .leading, spacing: 2) {
                if !words.tool.isEmpty {
                    Text(verbatim: words.tool)
                        .textStyle(.code)
                        .foregroundStyle(Theme.inkTertiary)
                }
                if let target = words.target {
                    Text(verbatim: target)
                        .textStyle(.code)
                        .foregroundStyle(Theme.ink)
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
    let decide: (Bool) -> Void

    var body: some View {
        // Side by side at the trailing edge, under the thumb; one above the
        // other when the type is too large for that.
        ViewThatFits(in: .horizontal) {
            HStack(spacing: 10) {
                Spacer(minLength: 0)
                deny
                allow
            }
            VStack(alignment: .trailing, spacing: 10) {
                allow
                deny
            }
            .frame(maxWidth: .infinity, alignment: .trailing)
        }
        .disabled(busy)
    }

    private var allow: some View {
        Button {
            decide(true)
        } label: {
            Text("Allow", comment: "Button that approves what the session asked to do.")
        }
        .buttonStyle(.ink)
        .accessibilityHint(words.grant)
        .accessibilityIdentifier("dock.approval.allow")
    }

    private var deny: some View {
        Button {
            decide(false)
        } label: {
            Text("Deny", comment: "Button that refuses what the session asked to do.")
        }
        .buttonStyle(.quiet)
        .accessibilityIdentifier("dock.approval.deny")
    }
}

/// The words of an approval. After mobile-native/src/session/askDockCopy.ts
/// (approvalCard), which reads the same wire values.
struct ApprovalWords {
    var wants: Text
    var tool: String
    /// Where Allow reaches, or the command it runs; nil when the hub could
    /// not name it. A path breaks only after a slash.
    var target: String?
    var requestedAs: String?
    /// The session's bounds, and how far Allow goes.
    var scope: Text
    /// What Allow grants, for VoiceOver's hint.
    var grant: Text

    // Wire values of SandboxEscalationRequested. Go writes them inline:
    // the tools in agent/session_escalation.go (escalatableTools), the
    // path floor there too, the kinds in agent/sandbox/escalation.go, and
    // the mode names in agent/sandbox/policy.go (modeNames).
    private static let readTool = "read_file"
    private static let unnamedPath = "<denied>"
    private static let shellKind = "shell"
    private static let readOnlyMode = "read-only"
    private static let projectModes: Set<String> = ["workspace-write", "restricted"]

    init(_ request: SandboxEscalationRequested) {
        tool = request.tool
        let reads = request.tool == Self.readTool
        let named = !request.deniedPath.isEmpty && request.deniedPath != Self.unnamedPath
        if request.kind == Self.shellKind, !request.command.isEmpty {
            wants = Text("Wants to run a command the sandbox blocked", comment: "What an approval is for.")
            target = request.command
        } else {
            wants =
                if reads {
                    Text("Wants to read outside the project", comment: "What an approval is for.")
                } else if request.mode == Self.readOnlyMode {
                    Text("Wants to write a file", comment: "What an approval is for, in a read-only session.")
                } else {
                    Text("Wants to write outside the project", comment: "What an approval is for.")
                }
            target = named ? Self.breakingAfterSlashes(request.deniedPath) : nil
            if named, !request.requestedPath.isEmpty, request.requestedPath != request.deniedPath {
                requestedAs = Self.breakingAfterSlashes(request.requestedPath)
            }
        }
        let bounds: Text =
            if request.mode == Self.readOnlyMode, !reads {
                Text("This session is read-only.", comment: "On an approval: the session's sandbox.")
            } else if Self.projectModes.contains(request.mode) {
                reads
                    ? Text("This session can only read inside its project folder.", comment: "On an approval: the session's sandbox.")
                    : Text("This session can only write inside its project folder.", comment: "On an approval: the session's sandbox.")
            } else {
                Text("The sandbox blocked this.", comment: "On an approval: the session's sandbox, when its mode is unknown.")
            }
        grant =
            named
            ? Text("Allow covers this file only. It will ask again for the next one.", comment: "On an approval: how far Allow goes.")
            : Text("Allow covers this one action.", comment: "On an approval: how far Allow goes.")
        let ran =
            request.partiallyRan
            ? Text(" Part of this may already have run.", comment: "On an approval, after the other sentences: some of the blocked work ran before the sandbox stopped it. Starts with a space.")
            : Text(verbatim: "")
        scope = Text("\(bounds) \(grant)\(ran)", comment: "On an approval: the session's sandbox, how far Allow goes, and whether part already ran.")
    }

    /// The path with a place to break after each slash, so a long path
    /// wraps between its parts and never inside a name.
    private static func breakingAfterSlashes(_ path: String) -> String {
        path.replacingOccurrences(of: "/", with: "/\u{200B}")
    }
}
