import AppWireTypes
import Foundation

struct DemoHubBuild {
    private(set) var running = "8d551b0"
    private(set) var runningChannel = "release"
    private var onDisk = "8d551b0"
    private var diskChannel = "release"
    private var starts = 0
    private var startedAt: String { Date(timeIntervalSince1970: Double(1_798_000_000 + starts)).ISO8601Format() }
    var health: HealthResponse { HealthResponse(version: running, startedAt: startedAt) }

    func check(_ requested: String) throws -> UpdateCheckResponse {
        let channel = requested.isEmpty ? runningChannel : requested
        guard ["release", "snapshot"].contains(channel) else { throw DemoWireError.invalidParams(channel) }
        let published = channel == "release" ? "b023e9c" : "a80e21d"
        return UpdateCheckResponse(channel: channel, buildChannel: runningChannel, currentVersion: running,
            currentCommit: running, latestCommit: published, updateAvailable: running != published, applicable: true,
            onDiskCommit: onDisk, installAvailable: onDisk != published, restartPending: onDisk != running,
            startedAt: startedAt, restartSupported: true, installTarget: "/Users/demo/.local/share/evener/bin/evener",
            installTargetMatchesLaunch: true)
    }

    mutating func install(_ requested: String) throws -> UpgradeResponse {
        let build = try check(requested)
        onDisk = build.latestCommit
        diskChannel = build.channel
        return UpgradeResponse(release: onDisk, channel: diskChannel, installed: [build.installTarget])
    }

    mutating func restart() -> HubRestartResponse {
        let response = HubRestartResponse(restarting: true, incarnation: startedAt, currentVersion: running, targetVersion: onDisk)
        running = onDisk
        runningChannel = diskChannel
        starts += 1
        return response
    }
}

extension DemoWorld {
    func residentList() -> DaemonListResponse {
        let timeout = 3_600_000
        let rows = sessions.values.filter { $0.isLive && $0.parentID == nil }.sorted { $0.title < $1.title }.map { item in
            let started = Date(timeIntervalSince1970: Double(item.createdAt) / 1000).ISO8601Format()
            let pid = 1_000 + (Int(item.incarnation.prefix(6), radix: 16) ?? 1)
            let identity = DaemonIdentity(ref: item.ref, pid: pid, startedAt: started, generation: item.incarnation)
            var blockers = [DaemonBlocker]()
            if item.status == .working { blockers.append(DaemonBlocker(category: "turn", sessionId: item.id)) }
            if !item.queue.isEmpty { blockers.append(DaemonBlocker(category: "input", sessionId: item.id)) }
            if item.pendingQuestion != nil || !item.escalations.isEmpty { blockers.append(DaemonBlocker(category: "question", sessionId: item.id)) }
            if item.goal?.status == GoalStatus.active.rawValue { blockers.append(DaemonBlocker(category: "autonomous", sessionId: item.id)) }
            if item.jobs.contains(where: \.isRunning) { blockers.append(DaemonBlocker(category: "job", sessionId: item.id)) }
            if item.watches.contains(where: { $0.state == .armed }) { blockers.append(DaemonBlocker(category: "watch", sessionId: item.id)) }
            for delegate in item.delegates where sessions[delegate.childID]?.status == .working {
                blockers.append(DaemonBlocker(category: "delegate", sessionId: item.id, delegateId: delegate.row.delegateId))
            }
            let lifecycle = DaemonLifecycle(phase: "resident", timeoutMillis: timeout, blockers: blockers)
            return DaemonResident(identity: identity, name: item.title, protocol: protocolVersion, compatibility: "compatible",
                archived: item.archived, probeState: "current", lifecycle: lifecycle, canRetire: !item.archived, canForceStop: true)
        }
        return DaemonListResponse(defaultTimeoutMillis: timeout, daemons: rows)
    }

    func retireResident(_ request: DaemonRetireParams) throws -> DaemonRetireResponse {
        guard let row = residentList().daemons.first(where: { $0.identity == request.identity }),
              row.canRetire, var life = row.lifecycle else { throw DemoWireError.invalidParams("Ownership changed") }
        if !life.blockers.isEmpty { return DaemonRetireResponse(accepted: false, lifecycle: life) }
        _ = try endSession(row.identity.ref)
        life.phase = "preparing"
        return DaemonRetireResponse(accepted: true, lifecycle: life)
    }

    func forceStopResident(_ request: ThreadForceStopParams) throws -> EmptyResponse {
        if let expected = request.expectedDaemon {
            guard expected.ref == request.ref,
                  residentList().daemons.contains(where: { $0.identity == expected && $0.canForceStop })
            else { throw DemoWireError.invalidParams("Ownership changed") }
        }
        return try endSession(request.ref)
    }
}
