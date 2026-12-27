import EvenerCore

/// What waits for the person's permission, with the buttons that answer it.
/// The transcript ends in a card for the first operation the sandbox stopped
/// (`TranscriptApproval`), the dock holds the first choice a harness waits on
/// (`AcpPermissionDock`), and each only counts the others.
@MainActor
struct PermissionRequest {
    struct Choice {
        let text: String
        let allows: Bool
        let decide: @MainActor () async -> Void
    }

    let id: String
    /// Whether its card is on screen.
    let isInFront: Bool
    /// Whether a decision is on its way, which disables the buttons.
    let isBusy: Bool
    let choices: [Choice]
    private let facts: [(String, JSON)]

    static func all(of scope: SessionScope) -> [PermissionRequest] {
        let approvals = scope.approvals, permissions = scope.acpPermissions
        let showsCard = scope.presentation.isReady && !scope.presentation.showingLocatedHistory
        let stopped = approvals.pending.enumerated().map { index, request in
            var facts: [(String, JSON)] = [
                ("kind", "sandbox"), ("tool", .string(request.tool)), ("path", .string(request.deniedPath)),
            ]
            if !request.requestedPath.isEmpty, request.requestedPath != request.deniedPath {
                facts.append(("asked", .string(request.requestedPath)))
            }
            facts.append(("mode", .string(request.mode)))
            if index == 0, approvals.unconfirmed { facts.append(("error", "the decision is not confirmed")) }
            return PermissionRequest(
                id: request.escalationId, isInFront: index == 0 && showsCard,
                isBusy: approvals.inFlight != nil || approvals.refreshing,
                choices: [("Allow once", true), ("Deny", false)].map { text, allows in
                    Choice(text: text, allows: allows) { await approvals.resolve(request, approve: allows) }
                },
                facts: facts)
        }
        let offered = permissions.pending.enumerated().map { index, request in
            var facts: [(String, JSON)] = [("kind", "harness"), ("title", .string(request.title))]
            if index == 0, permissions.unconfirmed { facts.append(("error", "the choice is not confirmed")) }
            return PermissionRequest(
                id: request.requestId, isInFront: index == 0,
                isBusy: permissions.inFlight != nil || permissions.refreshing,
                choices: request.options.map { option in
                    Choice(text: option.name, allows: option.kind.hasPrefix("allow")) {
                        await permissions.resolve(request, optionId: option.optionId)
                    }
                },
                facts: facts)
        }
        return stopped + offered
    }

    var json: JSON {
        var members: [(String, JSON)] = [("id", .string(id))] + facts
        members.append(("choices", .array(isInFront && !isBusy ? choices.map { .string($0.text) } : [])))
        if !isInFront { members.append(("offScreen", true)) }
        return .object(members)
    }
}
