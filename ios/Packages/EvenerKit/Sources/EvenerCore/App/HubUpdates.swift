import AppWire
import AppWireTypes
import Foundation
import Observation

/// Maintenance of the paired controller. An install changes the binary on disk;
/// a restart is complete only when a different process answers.
@MainActor @Observable
public final class HubUpdates {
    public enum Phase: Equatable { case ready, checking, installing, reconciling, restarting, restartUnconfirmed }
    public enum NextAction { case check, restart, install, installAndRestart }
    public private(set) var channel = ""
    public private(set) var check: UpdateCheckResponse?
    public private(set) var phase = Phase.ready
    public private(set) var error: String?
    public private(set) var checkedAt: Date?
    public private(set) var combinedUpdate = false
    @ObservationIgnored private let session: HubSession
    @ObservationIgnored private var revision = 0
    @ObservationIgnored private var baseline: (incarnation: String, version: String)?
    @ObservationIgnored private var checkGeneration = -1

    init(session: HubSession) { self.session = session }

    public var connected: Bool {
        if case .ready = session.connectionState { return true }
        return false
    }

    public var busy: Bool { phase != .ready && phase != .restartUnconfirmed }

    public var canInstall: Bool {
        guard canAct, let check else { return false }
        return check.applicable && (combinedUpdate ? check.updateAvailable : check.installAvailable) && check.checkError.isEmpty
            && (check.installTarget.isEmpty || check.installTargetMatchesLaunch)
    }

    public var canRestart: Bool { canAct && check?.restartSupported == true }

    public var nextAction: NextAction {
        if phase == .restartUnconfirmed, canRestart, let check, check.restartPending,
           let previous = usable(baseline?.incarnation), check.startedAt == previous { return .restart }
        guard phase == .ready else { return .check }
        if canRestart && check?.restartPending == true { return .restart }
        guard canInstall else { return .check }
        return canRestart || combinedUpdate ? .installAndRestart : .install
    }

    private var canAct: Bool {
        connected && !busy && checkGeneration == session.generation && check?.channel == channel
    }

    public func refresh(channel requested: String? = nil) async {
        guard phase != .installing, phase != .restarting, phase != .reconciling else { return }
        await read(requested ?? channel)
    }

    private func read(_ requested: String) async {
        revision += 1
        let request = revision
        var generation = session.generation
        channel = requested
        phase = .checking
        check = nil
        checkedAt = nil
        do {
            let method = WireMethod<UpdateCheckParams, UpdateCheckResponse>.evenerUpdateCheck
            let offer = try await session.call(WireMethod<UpdateCheckParams, UpdateOffer>(method.name),
                                                UpdateCheckParams(channel: requested)) { [session] _ in
                generation = session.generation
            }
            guard request == revision else { return }
            let result = offer.check
            guard requested.isEmpty || result.channel == requested else {
                throw MaintenanceError.channelChanged
            }
            channel = result.channel
            check = result
            combinedUpdate = offer.combined
            checkGeneration = generation
            checkedAt = session.clock.wallTime()
            if replaced(incarnation: result.startedAt, version: result.currentVersion) { baseline = nil }
            error = nil
        } catch {
            guard request == revision else { return }
            errorText(error)
        }
        phase = baseline == nil ? .ready : .restartUnconfirmed
    }

    public func install(restart afterInstall: Bool) async {
        guard canInstall, let checked = check else { return }
        if combinedUpdate && !afterInstall { return }
        phase = .installing
        error = nil
        if combinedUpdate {
            baseline = ("", checked.currentVersion)
            do {
                let result = try await session.call(.evenerUpdateApply, UpdateApplyParams(channel: checked.channel),
                                                    timeout: .seconds(360))
                if !result.restarting {
                    baseline = nil
                    await read(checked.channel)
                    return
                }
            } catch {
                if !mayHaveRun(error) {
                    baseline = nil
                    errorText(error)
                    phase = .ready
                    return
                }
            }
            await waitForRestart(channel: checked.channel)
            return
        }
        do {
            _ = try await session.call(.evenerUpgrade, UpgradeParams(requested: checked.channel), timeout: .seconds(360))
        } catch {
            if !mayHaveRun(error) {
                errorText(error)
                phase = .ready
                return
            }
            // The hub may have installed the build. Only reread; a missing
            // install receipt must never lead to a second install or a restart.
            phase = .reconciling
            await read(checked.channel)
            if check?.installAvailable == true {
                self.error = "The install reply was lost. The hub still reports an update available."
            }
            return
        }
        if afterInstall && checked.restartSupported { await restart(checked) }
        else { await read(checked.channel) }
    }

    public func restart() async {
        guard canRestart, let check else { return }
        await restart(check)
    }

    private func restart(_ checked: UpdateCheckResponse) async {
        phase = .restarting
        error = nil
        let before = await health()
        baseline = (usable(before?.startedAt) ?? checked.startedAt, before?.version ?? checked.currentVersion)
        do {
            let result = try await session.call(.evenerHubRestart, HubRestartParams(), timeout: .seconds(30))
            guard result.restarting else { throw MaintenanceError.restartRefused }
            if let previous = usable(result.incarnation) { baseline?.incarnation = previous }
        } catch {
            if !mayHaveRun(error) {
                baseline = nil
                await read(checked.channel)
                errorText(error)
                return
            }
        }
        await waitForRestart(channel: checked.channel)
    }

    private func waitForRestart(channel: String) async {
        phase = .restarting
        let deadline = session.clock.now() + .seconds(30)
        repeat {
            if let now = await health(), replaced(incarnation: now.startedAt, version: now.version) {
                baseline = nil
                await read(channel)
                return
            }
            do { try await session.clock.sleep(for: .seconds(1)) } catch { break }
        } while session.clock.now() < deadline
        // The previous offer predates the restart. Keep the evidence visible,
        // but don't act on it until a fresh read establishes what's running.
        checkGeneration = -1
        phase = .restartUnconfirmed
    }

    private func health() async -> HealthResponse? {
        guard let response = try? await session.get(path: "/api/health", responseLimit: 16 * 1024),
              response.status == 200 else { return nil }
        return try? JSONDecoder().decode(HealthResponse.self, from: response.body)
    }

    private func replaced(incarnation: String, version: String) -> Bool {
        guard let baseline else { return false }
        if let before = usable(baseline.incarnation) {
            guard let now = usable(incarnation) else { return false }
            return now != before
        }
        return !version.isEmpty && !baseline.version.isEmpty && version != baseline.version
    }

    private func usable(_ time: String?) -> String? {
        guard let time, !time.isEmpty, !time.hasPrefix("0001-01-01") else { return nil }
        return time
    }

    private func mayHaveRun(_ error: Error) -> Bool {
        let connection = error as? HubConnectionError
        return connection == .connectionLost || connection == .timedOut
    }

    private func errorText(_ failure: Error) {
        error = (failure as? WireCallError)?.message ?? failure.localizedDescription
    }
}

@MainActor @Observable
public final class HostInventoryState {
    public private(set) var rows: [HostRow] = []
    public private(set) var loaded = false
    private var receipts: [String: OperationRecord] = [:]

    public init() {}

    public func record(_ operation: OperationRecord) {
        receipts[operation.host] = operation
    }

    public func receipt(for host: HostRow) -> OperationRecord? {
        guard let record = receipts[host.name], record.generation == host.generation,
              record.incarnationId == host.incarnationId else { return nil }
        return record
    }

    public func load(from session: HubSession) async throws {
        rows = try await session.call(.evenerHostList, NoParams()).hosts
        loaded = true
        for host in rows {
            guard let record = receipt(for: host), record.inProgress else { continue }
            let records = try await session.hostOperations(for: host, tracking: record.id)
            if let current = records.first(where: { $0.id == record.id }) { receipts[host.name] = current }
        }
    }
}

/// Opening a plan replaces the previous review for that host. Only explicit
/// selection requests one, and only confirmation submits its operation ID.
@MainActor @Observable
public final class HostUpdateReview {
    private let session: HubSession
    private var selection: (id: String, incarnation: String, generation: Int)?
    private var offer: HostPlanPlanned?

    public init(session: HubSession) { self.session = session }
    public var plan: HostPlan? { offer?.plan }
    public var operations: [OperationRecord] = []
    public var activeOperation: OperationRecord? { operations.first(where: \.inProgress) }

    public func cancel() {
        selection = nil
        offer = nil
    }

    public func select(_ host: HostRow) async throws {
        cancel()
        guard host.canReviewUpdate else { throw HostSettingsError.changed }
        guard activeOperation == nil else { return }
        let id = UUID().uuidString
        selection = (id, host.incarnationId, session.generation)
        let result = try await session.call(.evenerHostPlan, HostPlanParams(name: host.name))
        guard selection?.id == id else { return }
        guard selection?.generation == session.generation else { throw HostSettingsError.changed }
        switch result {
        case .hostPlanPlanned(let response):
            guard response.plan.host == host.name, response.plan.generation == host.generation,
                  !response.token.isEmpty else { throw HostSettingsError.changed }
            offer = response
        case .hostPlanNoToken(let refusal):
            throw MaintenanceError.noPlan(refusal.diagnostic?.summary ?? refusal.staleFacts.message)
        case .unknown: throw MaintenanceError.noPlan("")
        }
    }

    public func deploy(to host: HostRow, inventory: HostInventoryState) async throws -> String {
        guard let selection, let offer, host.canReviewUpdate, host.name == offer.plan.host,
              host.generation == offer.plan.generation, host.incarnationId == selection.incarnation,
              session.generation == selection.generation else { throw HostSettingsError.changed }
        do {
            let receipt = try await session.call(.evenerHostDeploy, HostDeployParams(name: host.name,
                token: offer.token, operationId: selection.id))
            // The operator can return to the list before the editor reads operation history.
            inventory.record(OperationRecord(id: receipt.id, clientOperationId: receipt.clientOperationId,
                host: host.name, generation: host.generation, incarnationId: host.incarnationId,
                kind: "deploy", state: receipt.state))
            if self.selection?.id == selection.id { cancel() }
            return receipt.id
        } catch let error as WireCallError {
            if self.selection?.id == selection.id,
               error.evenerErrorInfo == ErrorInfo.tokenExpired.rawValue || error.evenerErrorInfo == ErrorInfo.tokenSuperseded.rawValue {
                cancel()
            }
            throw error
        }
    }
}

extension HostRow {
    public var canReviewUpdate: Bool { !removed && !midAttach && openRemnantId.isEmpty }
}

extension OperationRecord {
    public var inProgress: Bool { state == .pending || state == .running }
}

/// At the supported v7 floor the combined action is specified by the absence
/// of restartSupported. A modern hub's explicit false permits install alone.
private struct UpdateOffer: Decodable {
    let check: UpdateCheckResponse
    let combined: Bool
    private enum Field: String, CodingKey { case restartSupported }
    init(from decoder: Decoder) throws {
        check = try UpdateCheckResponse(from: decoder)
        combined = try !decoder.container(keyedBy: Field.self).contains(.restartSupported)
    }
}

private enum MaintenanceError: LocalizedError {
    case channelChanged, restartRefused
    case noPlan(String)
    var errorDescription: String? {
        switch self {
        case .channelChanged: "The hub checked a different channel. Check again before installing."
        case .restartRefused: "The hub did not accept the restart."
        case .noPlan(let reason): reason.isEmpty ? "The hub couldn't prepare an update. Review the host's status." : reason
        }
    }
}
