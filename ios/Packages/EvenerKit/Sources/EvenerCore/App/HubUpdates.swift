import AppWire
import AppWireTypes
import Foundation
import Observation

/// Maintenance of the paired controller. An install changes the binary on disk;
/// a restart is complete only when a different process answers.
@MainActor @Observable
public final class HubUpdates {
    public enum Phase: Equatable { case ready, checking, installing, reconciling, restarting, restartUnconfirmed }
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
    var errorDescription: String? {
        switch self {
        case .channelChanged: "The hub checked a different channel. Check again before installing."
        case .restartRefused: "The hub did not accept the restart."
        }
    }
}
