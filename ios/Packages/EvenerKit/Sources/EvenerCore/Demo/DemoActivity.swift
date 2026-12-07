import AppWireTypes
import Foundation

extension NotesHumanSetResponse: DemoReceipted {}

extension DemoWorld {
    // MARK: evener/activity/read

    /// The pulse of each live top-level session, sorted by ref
    /// (cmd/evener-hub/app_activity.go:16-86): seven one-minute counts,
    /// oldest first, over the whole tree, with quiet time only while working
    /// without running subagents (internal/appsource/local_daemon.go:2184-2190).
    func activityRead(_ params: ActivityReadParams) throws -> ActivityReadResponse {
        guard params.refs.count <= 500 else { throw DemoWireError.invalidParams("at most 500 refs") }
        let now = nowMs
        let wanted = Set(params.refs)
        let rows = topLevelSessions.filter { $0.isLive && (wanted.isEmpty || wanted.contains($0.ref)) }
            .map { session -> SessionActivity in
                let minutes = (0..<7).map { bucket -> Int in
                    let start = now - (7 - bucket) * 60_000
                    return session.activity.filter { $0 >= start && $0 < start + 60_000 }.count
                }
                let runningSubagents = session.delegates.filter { $0.row.status == DelegatePhase.running.rawValue }.count
                let lastMoved = session.activity.last ?? session.updatedAt
                let quiet = session.status == .working && runningSubagents == 0 ? now - lastMoved : nil
                return SessionActivity(
                    ref: session.ref, minutes: minutes, runningSubagents: runningSubagents, quietForMs: quiet,
                    latestIntent: session.latestIntent, lastMovedAt: lastMoved)
            }
        return ActivityReadResponse(sessions: rows.sorted { $0.ref < $1.ref })
    }

    // MARK: Session activity

    /// Where the session sits in its tree (appwire/session_activity.go:252-256,
    /// agent/session_activity.go:94-178). The epoch names the read source's
    /// incarnation, which never changes in the demo.
    private func activityContext(_ session: DemoSession) -> SessionActivityContext {
        let root = session.parentID.flatMap { sessions[$0] } ?? session
        let delegate = root.delegates.first { $0.childID == session.id }
        return SessionActivityContext(
            ref: session.ref, sessionId: session.id, rootRef: root.ref,
            parentRef: session.parentID == nil ? "" : root.ref, delegateId: delegate?.row.delegateId ?? "",
            delegateName: delegate?.row.name ?? "",
            ancestors: session.parentID == nil
                ? [] : [SessionActivityAncestor(ref: root.ref, sessionId: root.id, title: root.title)],
            ancestryKnown: true, epoch: DemoIDs.hex(of: "epoch:\(root.id)", count: 24), availability: "live",
            reportPreview: true)
    }

    /// The sessions a scope covers: the session alone, or it and every
    /// session below it (agent/session_activity.go:418-423).
    private func owners(_ session: DemoSession, _ scope: SessionActivityScope) -> [DemoSession] {
        scope == .subtree ? [session] + children(of: session) : [session]
    }

    private func counts(_ statuses: [(active: Bool, failed: Bool)]) -> SessionActivityCounts {
        let active = statuses.filter(\.active).count
        let failed = statuses.filter { !$0.active && $0.failed }.count
        return SessionActivityCounts(known: true, total: statuses.count, active: active, failed: failed,
                                     completed: statuses.count - active - failed)
    }

    /// agent/session_activity.go:478-602: counts of delegates, background
    /// shell jobs and watches in scope.
    func sessionActivityRead(_ params: SessionActivityReadParams) throws -> SessionActivitySummary {
        let session = try session(ref: params.ref)
        let scope = params.scope.rawValue.isEmpty ? SessionActivityScope.session : params.scope
        let scoped = owners(session, scope)
        return SessionActivitySummary(
            context: activityContext(session), scope: scope,
            delegates: counts(scoped.flatMap(\.delegates).map {
                ($0.row.status == DelegatePhase.running.rawValue, $0.row.outcome == DelegateOutcome.failed.rawValue)
            }),
            jobs: counts(scoped.flatMap(\.jobs).map { ($0.isRunning, $0.row.outcome == "failure") }),
            watches: counts(scoped.flatMap(\.watches).map { ($0.watch.active, false) }))
    }

    /// Every row fits one page, so the first page is complete. A cursor is
    /// never minted, so any cursor a client sends is stale
    /// (agent/session_activity_cursor.go:191-234).
    private func firstPage(_ params: SessionActivityListParams) throws -> (DemoSession, SessionActivityScope) {
        guard params.cursor.isEmpty else { throw DemoWireError.activityCursorStale }
        return try activityListScope(params)
    }

    private func activityListScope(_ params: SessionActivityListParams) throws -> (DemoSession, SessionActivityScope) {
        guard params.limit >= 0 else { throw DemoWireError.invalidParams("limit must not be negative") }
        let session = try session(ref: params.ref)
        return (session, params.scope.rawValue.isEmpty ? .session : params.scope)
    }

    /// Newest first (agent/session_activity_delegates.go:148-155).
    func delegatesList(_ params: SessionActivityListParams) throws -> SessionDelegatesResponse {
        let (session, scope) = try activityListScope(params)
        let rows = owners(session, scope).flatMap(\.delegates).map(\.row)
            .sorted { ($0.runStartedAt, $0.delegateId) > ($1.runStartedAt, $1.delegateId) }
        if let size = delegatePageSize {
            let prefix = "\(session.ref):\(scope.rawValue):"
            let start: Int
            if params.cursor.isEmpty {
                start = 0
            } else if params.cursor.hasPrefix(prefix), let offset = Int(params.cursor.dropFirst(prefix.count)),
                      offset > 0, offset < rows.count {
                start = offset
            } else {
                throw DemoWireError.activityCursorStale
            }
            let end = min(start + size, rows.count)
            return SessionDelegatesResponse(
                context: activityContext(session), scope: scope,
                page: SessionActivityPage(nextCursor: end == rows.count ? "" : prefix + String(end), complete: end == rows.count),
                delegates: Array(rows[start..<end]))
        }
        guard params.cursor.isEmpty else { throw DemoWireError.activityCursorStale }
        return SessionDelegatesResponse(
            context: activityContext(session), scope: scope, page: SessionActivityPage(complete: true), delegates: rows)
    }

    func jobsList(_ params: SessionActivityListParams) throws -> SessionJobsResponse {
        let (session, scope) = try firstPage(params)
        let rows = owners(session, scope).flatMap(\.jobs).map(\.row)
            .sorted { ($0.startedAt, $0.jobId) > ($1.startedAt, $1.jobId) }
        return SessionJobsResponse(
            context: activityContext(session), scope: scope, page: SessionActivityPage(complete: true), jobs: rows)
    }

    func watchesList(_ params: SessionActivityListParams) throws -> SessionWatchesResponse {
        let (session, scope) = try firstPage(params)
        let rows = owners(session, scope).flatMap(\.watches)
            .sorted { ($0.watch.createdAt, $0.watch.id) > ($1.watch.createdAt, $1.watch.id) }
        return SessionWatchesResponse(
            context: activityContext(session), scope: scope, page: SessionActivityPage(complete: true), watches: rows)
    }

    // MARK: evener/jobs/output

    /// A byte page ending at `beforeBytes` or the end, at most `maxBytes`
    /// long (agent/jobs_panel.go:27-87, agent/internal/jobstore/output.go:592-611).
    /// The demo retains every byte.
    func jobsOutput(_ params: JobsOutputParams) throws -> JobsOutputResponse {
        let session = try session(ref: params.ref)
        guard let job = owners(session, .subtree).flatMap(\.jobs).first(where: { $0.row.jobId == params.jobId }) else {
            throw DemoWireError.invalidParams("job not found: \(params.jobId)")
        }
        let bytes = Data(job.output.utf8)
        let maxBytes = params.maxBytes <= 0 ? 4096 : min(params.maxBytes, 65536)
        let end = params.beforeBytes ?? bytes.count
        guard end >= 0, end <= bytes.count else { throw DemoWireError.invalidParams("invalid job output beforeBytes") }
        let start = max(0, end - maxBytes)
        let slice = bytes.subdata(in: start..<end)
        let text = String(data: slice, encoding: .utf8)
        return JobsOutputResponse(data: JobOutputPage(
            offsetBytes: start, bytesReturned: slice.count, totalBytes: bytes.count, retainedStartBytes: 0,
            encoding: text == nil ? "base64" : "utf8", data: text ?? slice.base64EncodedString()))
    }

    // MARK: Tasks, goal, notes, links

    /// server/appwire_jobs_models.go:13-15: the session's task list.
    func tasksList(_ params: TaskListParams) throws -> TaskListResponse {
        TaskListResponse(data: try session(ref: params.ref).tasks ?? [])
    }

    /// server/appwire_turn_handlers.go:115-137: ends one delegate's run.
    func delegateStop(_ params: DelegateStopParams) throws -> DelegateStopResponse {
        let root = try session(ref: params.ref, threadID: params.threadId)
        guard !params.delegateId.isEmpty else { throw DemoWireError.invalidParams("delegateId is required") }
        guard let index = root.delegates.firstIndex(where: { $0.row.delegateId == params.delegateId }) else {
            throw DemoWireError.resourceNotFound("unknown delegate \(params.delegateId)")
        }
        guard root.delegates[index].row.status == DelegatePhase.running.rawValue else {
            return DelegateStopResponse(outcome: .notRunning)
        }
        if let child = sessions[root.delegates[index].childID], child.status == .working {
            _ = interrupt(child, at: nowMs)
        }
        var row = root.delegates[index].row
        row.lifecycle = DelegatePhase.idle.rawValue
        row.phase = DelegatePhase.idle.rawValue
        row.status = DelegatePhase.idle.rawValue
        row.outcome = DelegateOutcome.stopped.rawValue
        row.terminal = true
        row.runEndedAt = DemoTime.rfc3339(nowMs)
        row.projectionRevision += 1
        root.delegates[index].row = row
        activityChanged(root, .delegates)
        return DelegateStopResponse(outcome: .stopping)
    }

    /// server/appwire_turn_handlers.go:285-303: sets or clears the goal; an
    /// idle session starts working toward a new goal.
    func goalSet(_ params: GoalSetParams) throws -> GoalSetResponse {
        let session = try session(ref: params.ref)
        let objective = params.objective.trimmingCharacters(in: .whitespacesAndNewlines)
        session.goal = objective.isEmpty ? nil : GoalState(objective: objective, status: GoalStatus.active.rawValue)
        emit(.evenerGoalUpdated, GoalUpdatedParams(threadId: session.id, ref: session.ref, goal: session.goal),
             toSubscribersOf: session.id)
        guard !objective.isEmpty, session.status != .working, session.isLive else { return GoalSetResponse(started: false) }
        play(replyScript(for: session, to: objective, input: .steering(objective, kind: .goalObjective)), on: session)
        return GoalSetResponse(started: true)
    }

    /// Stores the person's note, clipped to 1000 characters, and announces
    /// both notes (appwire/types_thread.go:526-529).
    func notesHumanSet(_ params: NotesHumanSetParams) throws -> NotesHumanSetResponse {
        let session = try session(ref: params.ref)
        let id = params.clientMutationId.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !id.isEmpty, !params.expectedInstanceId.isEmpty else {
            throw DemoWireError.invalidParams("clientMutationId and expectedInstanceId are required")
        }
        if let stored = session.mutations[params.clientMutationId] {
            var replay = try stored.result.decode(NotesHumanSetResponse.self)
            replay.receipt.disposition = .replayed
            return replay
        }
        guard params.expectedInstanceId == session.instanceID else {
            throw DemoWireError.mutationRefused("thread instance is stale", clientMutationId: params.clientMutationId,
                                                journaled: false)
        }
        session.humanNote = String(params.note.unicodeScalars.prefix(1000).map(Character.init))
        let response = NotesHumanSetResponse(note: session.humanNote, receipt: MutationReceipt(
            clientMutationId: params.clientMutationId, disposition: .applied, threadId: session.id,
            instanceId: session.instanceID, projectionState: .reflected))
        session.mutations[params.clientMutationId] = DemoStoredMutation(
            method: WireMethod.notesHumanSet.name, fingerprint: DemoWire.fingerprint(params),
            result: try JSONValue(encoding: response), receipt: response.receipt)
        emit(.evenerNotesUpdated, NotesUpdatedParams(
            threadId: session.id, ref: session.ref, humanNote: session.humanNote, agentNote: session.agentNote),
             toSubscribersOf: session.id)
        return response
    }

    /// server/appwire_turn_handlers.go:371-375: removes one link by id. A
    /// resend of a removal that already applied succeeds again.
    func urlsRemove(_ params: UrlsRemoveParams) throws -> UrlsRemoveResponse {
        let session = try session(ref: params.ref)
        guard !params.clientMutationId.isEmpty, !params.expectedInstanceId.isEmpty else {
            throw DemoWireError.invalidParams("clientMutationId and expectedInstanceId are required")
        }
        guard let index = session.urls.firstIndex(where: { $0.id == params.id }) else {
            if session.mutations[params.clientMutationId] != nil { return UrlsRemoveResponse() }
            throw DemoWireError.invalidParams("no URL entry with id \"\(params.id)\"")
        }
        session.urls.remove(at: index)
        session.mutations[params.clientMutationId] = DemoStoredMutation(
            method: WireMethod.urlsRemove.name, fingerprint: DemoWire.fingerprint(params), result: .object([:]),
            receipt: MutationReceipt(clientMutationId: params.clientMutationId, disposition: .applied,
                                     threadId: session.id, instanceId: session.instanceID, projectionState: .reflected))
        emit(.evenerUrlsUpdated, UrlsUpdatedParams(threadId: session.id, ref: session.ref, urls: session.urls),
             toSubscribersOf: session.id)
        return UrlsRemoveResponse()
    }
}
