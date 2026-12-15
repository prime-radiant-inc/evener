import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The harness permission choice the session waits on: the harness's own
/// title for what it asks, offered beside the native sandbox approvals.
/// `AcpPermissionDockActions`, which the dock keeps in sight below the part
/// that scrolls, holds one button for each option the harness offered.
struct AcpPermissionDock: View {
    let scope: SessionScope

    var body: some View {
        let permissions = scope.acpPermissions
        if let request = permissions.pending.first {
            AcpPermissionCard(
                request: request,
                waiting: permissions.pending.count - 1,
                busy: permissions.inFlight != nil || permissions.refreshing,
                unconfirmed: permissions.unconfirmed
            )
            // What the option buttons decide starts in sight, whatever else
            // the dock holds above it and however the room changes.
            .keptInDockSight("dock.acp.permission", while: true, anchor: .top)
        }
    }
}

/// One button per offered option. The dock keeps them out of the part that
/// scrolls, so they can be reached whatever the room, with the keyboard up
/// as well.
struct AcpPermissionDockActions: View {
    let scope: SessionScope
    /// The person decided, and the hub confirmed it.
    let decided: () -> Void

    var body: some View {
        let permissions = scope.acpPermissions
        if let request = permissions.pending.first {
            VStack(alignment: .trailing, spacing: 10) {
                ForEach(request.options, id: \.optionId) { option in
                    Button {
                        decide(request, optionId: option.optionId)
                    } label: {
                        Text(verbatim: option.name)
                    }
                    .buttonStyle(.ink)
                    .accessibilityIdentifier("dock.acp.permission.option.\(option.optionId)")
                }
                if !permissions.humanDecisionsAvailable {
                    Text("Harness permissions require the Hub's web app on this phone.", comment: "On a harness permission: this paired app cannot present the human-presence signal the hub requires.")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkSecondary)
                }
            }
            .disabled(permissions.inFlight != nil || permissions.refreshing || !permissions.humanDecisionsAvailable)
            .dockDecisionSurface()
            // A decision the hub never answered is settled by reading the
            // session again, here, so there is nothing for the person to
            // press.
            .task(id: permissions.unconfirmed) {
                var failures = 0
                while permissions.unconfirmed, !Task.isCancelled {
                    await permissions.refresh()
                    guard permissions.unconfirmed else { return }
                    failures += 1
                    try? await Task.sleep(for: RetryBackoff.delay(afterFailures: failures))
                }
            }
        }
    }

    private func decide(_ request: ACPPermission, optionId: String) {
        let permissions = scope.acpPermissions
        Task {
            // The store sends it only if this card is still the pending
            // entry and nothing else is in flight.
            await permissions.resolve(request, optionId: optionId)
            let gone = !permissions.pending.contains { $0.requestId == request.requestId }
            if gone, !permissions.unconfirmed { decided() }
        }
    }
}

private struct AcpPermissionCard: View {
    let request: ACPPermission
    /// How many more permission choices wait behind this one.
    let waiting: Int
    let busy: Bool
    let unconfirmed: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            DockCardHeader(
                signal: .needsYou,
                state: Text("Permission", comment: "State word: the session waits on a harness permission choice.")
            ) {
                if waiting > 0 {
                    Text(
                        "\(waiting) more waiting",
                        comment: "On a harness permission choice: how many more choices wait behind it.")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkTertiary)
                }
            }
            if !request.title.isEmpty {
                Text(verbatim: request.title)
                    .textStyle(.rowTitle)
                    .foregroundStyle(Theme.ink)
            }
            status
        }
        .padding(16)
        .dockCardSurface()
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("dock.acp.permission")
    }

    @ViewBuilder private var status: some View {
        if unconfirmed {
            Text(
                "Couldn't confirm that choice. Checking with the hub.",
                comment: "On a harness permission choice: the decision was sent and no answer came back; the app is re-reading the session.")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
        } else if busy {
            AfterAMoment {
                Text("Sending your choice", comment: "On a harness permission choice, while the decision is on its way to the hub.")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
    }
}
