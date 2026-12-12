import AppWire
import AppWireTypes
import Foundation
import Observation

/// A controller's candidate resources, including dependencies that must already exist on the remote.
public struct ProvisionChoices {
    public let items: [ProvisionPlanItem]
    private let byID: [String: ProvisionPlanItem]
    private var selected: Set<String>

    public init(items: [ProvisionPlanItem] = []) {
        self.items = items
        byID = Dictionary(items.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        selected = Set(items.filter {
            $0.canSelect && $0.defaultSelected && $0.action != .conflict && $0.kind != "credential-json"
        }.map(\.id))
    }

    public func canToggle(_ item: ProvisionPlanItem) -> Bool {
        item.canSelect && (item.action != .conflict || item.canOverwrite) && item.dependsOn.allSatisfy { id in
            guard let dependency = byID[id] else { return true }
            if !dependency.canSelect { return dependency.action == .unchanged }
            if dependency.action == .conflict || id.hasPrefix("provider:") { return selected.contains(id) }
            return true
        }
    }

    public func contains(_ item: ProvisionPlanItem) -> Bool { selected.contains(item.id) && canToggle(item) }

    public mutating func set(_ item: ProvisionPlanItem, selected next: Bool) {
        guard canToggle(item) else { return }
        var waiting = [item]
        var visited = Set<String>()
        while let candidate = waiting.popLast() {
            guard visited.insert(candidate.id).inserted else { continue }
            if next {
                selected.insert(candidate.id)
                waiting += candidate.dependsOn.compactMap { byID[$0] }.filter {
                    $0.canSelect && $0.action != .conflict && $0.kind != "credential-json"
                }
            } else {
                selected.remove(candidate.id)
                waiting += items.filter { $0.dependsOn.contains(candidate.id) }
            }
        }
    }

    public var selections: [ProvisionSelection] {
        let chosen = items.filter(contains)
        guard !chosen.isEmpty else { return [] }
        let ids = Set(chosen.map(\.id))
        let signIns = items.filter { item in
            item.action == .actionNeeded && !item.instanceName.isEmpty && item.dependsOn.allSatisfy { id in
                byID[id] == nil || byID[id]?.action == .unchanged || ids.contains(id)
            }
        }
        return chosen.map { ProvisionSelection(id: $0.id, overwrite: $0.action == .conflict) }
            + signIns.map { ProvisionSelection(id: $0.id) }
    }
}

/// Persists the exact controller operation before sending. A dropped reply, navigation away or app
/// restart can only recover or repeat the same guarded operation on the same host incarnation.
@MainActor @Observable
public final class HostProvisioning {
    public let host: HostRow
    public let session: HubSession
    private let persistence: any Persistence
    private let key: String
    public private(set) var plan: HostProvisionPlanResponse?
    public var choices = ProvisionChoices()
    public private(set) var pending: HostProvisionRunParams?
    public private(set) var record: OperationRecord?
    public private(set) var submitting = false
    private var inspectedGeneration: Int?
    private var reportRead = 0

    init(session: HubSession, host: HostRow, persistence: any Persistence) {
        self.session = session
        self.host = host
        self.persistence = persistence
        key = "provision.\(session.hub.id).\(host.name).\(host.incarnationId).\(host.generation)"
        pending = try? persistence.load(HostProvisionRunParams.self, forKey: key)
    }

    public var canInspectAgain: Bool {
        !submitting && (pending == nil || record.map { [.complete, .failed, .interrupted].contains($0.state) } == true)
    }

    public var canApply: Bool {
        guard let plan else { return false }
        return pending == nil && !submitting && session.isConnectionReady && session.features.hostProvisionV1
            && session.generation == inspectedGeneration && plan.attached && plan.remoteSupportsBundle && !choices.selections.isEmpty
    }

    public func inspect() async throws {
        guard canInspectAgain, session.features.hostProvisionV1, session.isConnectionReady,
              !host.removed, host.openRemnantId.isEmpty else { throw HostSettingsError.changed }
        inspectedGeneration = nil
        plan = nil
        choices = ProvisionChoices()
        let generation = session.generation
        let next = try await session.call(.evenerHostProvisionPlan, HostProvisionPlanParams(name: host.name), timeout: .seconds(120))
        try Task.checkCancellation()
        guard generation == session.generation, canInspectAgain, next.host == host.name, next.generation == host.generation,
              !host.incarnationId.isEmpty, next.incarnationId == host.incarnationId else { throw HostSettingsError.changed }
        if pending != nil { try persistence.remove(forKey: key) }
        pending = nil
        record = nil
        plan = next
        choices = ProvisionChoices(items: next.items)
        inspectedGeneration = generation
    }

    public func apply() async throws {
        guard canApply else { throw HostSettingsError.changed }
        let request = HostProvisionRunParams(name: host.name, operationId: UUID().uuidString,
            generation: host.generation, incarnationId: host.incarnationId, selections: choices.selections)
        try persistence.save(request, forKey: key)
        pending = request
        try await submit(request)
    }

    public func retryPending() async throws {
        guard let pending, !submitting, session.features.hostProvisionV1, session.isConnectionReady else { throw HostSettingsError.changed }
        try await readReport()
        guard record == nil, self.pending == pending, !submitting else { return }
        try await submit(pending)
    }

    private func submit(_ request: HostProvisionRunParams) async throws {
        submitting = true
        defer { submitting = false }
        do {
            let accepted = try await session.call(.evenerHostProvisionRun, request, timeout: .seconds(120))
            guard accepted.clientOperationId == request.operationId, !accepted.id.isEmpty else { throw HostSettingsError.changed }
        } catch let refusal as WireCallError {
            try persistence.remove(forKey: key)
            pending = nil
            throw refusal
        }
    }

    public func readReport() async throws {
        guard let pending else { return }
        reportRead += 1
        let read = reportRead
        let page = try await session.call(.evenerHostOperations, HostOperationsParams(name: host.name, operationId: pending.operationId,
            generation: host.generation, incarnationId: host.incarnationId))
        try Task.checkCancellation()
        guard read == reportRead, self.pending == pending, page.generation == host.generation, page.incarnationId == host.incarnationId else { return }
        if let found = page.operations.first(where: {
            $0.host == host.name && $0.generation == host.generation && $0.incarnationId == host.incarnationId
                && $0.kind == "provision" && $0.clientOperationId == pending.operationId
        }) { record = found }
    }
}
