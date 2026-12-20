import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/sessionActivityPresentation.ts (the
// tree over loaded rows), activityData.ts (active work) and
// mobile-native/src/subagents/subagentModel.ts (the flat list, states and
// sections). Everything here is a fact; the views word it.

// MARK: Tree

/// One session in the activity tree: the delegates and jobs it owns.
public struct ActivitySessionNode: Hashable, Sendable {
    public var ref: String
    public var sessionId: String?
    public var entries: [ActivityEntry] = []
    public var counts = ActivityNodeCounts()
}

/// Work under a session node, its own and its descendants'.
public struct ActivityNodeCounts: Hashable, Sendable {
    public var active = 0
    public var failed = 0
    public var completed = 0
    /// Every row the counts need was loaded and placed.
    public var complete = false
}

public enum ActivityEntry: Hashable, Sendable {
    case delegate(ActivityDelegateNode)
    case job(JobActivityJob)
}

/// A delegate row and, when its own session owns loaded work, that session.
public struct ActivityDelegateNode: Hashable, Sendable {
    public var delegate: SessionDelegate
    // An array, because a struct cannot hold itself directly.
    private var childStorage: [ActivitySessionNode] = []

    public var child: ActivitySessionNode? {
        get { childStorage.first }
        set { childStorage = newValue.map { [$0] } ?? [] }
    }

    init(_ delegate: SessionDelegate) {
        self.delegate = delegate
    }
}

/// The activity store's loaded rows arranged as a tree.
public struct SessionActivityPresentation: Hashable, Sendable {
    /// Nil until a context is known.
    public var root: ActivitySessionNode?
    public var watches: [SessionWatch]
    /// The delegates and jobs are whole and every row found its owner.
    public var complete: Bool
    public var pending: Bool
    public var issues: [SessionActivityIssue]
}

/// Which loaded delegate row is each row's parent, and which rows sit in a cycle.
struct DelegateLineage {
    var parentOf: [Int: Int] = [:]
    var cyclic: Set<Int> = []
    var byChildRef: [String: [Int]] = [:]
}

/// Links each row to the loaded delegate whose child session owns it, never
/// across a declared root ref, and finds rows whose ancestry loops.
func resolveDelegateParents(_ rows: [SessionDelegate], rootRefs: Set<String>) -> DelegateLineage {
    var lineage = DelegateLineage()
    for (at, row) in rows.enumerated() { lineage.byChildRef[row.childRef, default: []].append(at) }
    for (at, row) in rows.enumerated() where !rootRefs.contains(row.ownerRef) {
        lineage.parentOf[at] = lineage.byChildRef[row.ownerRef]?.first { candidate in
            rows[candidate].rootRef == row.rootRef
                && (row.parentDelegateId.isEmpty || rows[candidate].delegateId == row.parentDelegateId)
        }
    }
    for at in rows.indices {
        var seen: Set<Int> = [at]
        var ancestor = lineage.parentOf[at]
        while let current = ancestor {
            if seen.contains(current) {
                lineage.cyclic.insert(at)
                break
            }
            seen.insert(current)
            ancestor = lineage.parentOf[current]
        }
    }
    return lineage
}

extension SessionActivityStore {
    /// The loaded rows as a tree. Summary counts stay the store's; these
    /// counts are of loaded rows only.
    public var presentation: SessionActivityPresentation {
        projectSessionActivity(
            context: context,
            delegates: delegates,
            jobs: jobs,
            watches: watches,
            summaryPending: summaryState.pending
        )
    }
}

func projectSessionActivity(
    context: SessionActivityContext?,
    delegates: ActivityCollection<SessionDelegate>,
    jobs: ActivityCollection<JobActivityJob>,
    watches: ActivityCollection<SessionWatch>,
    summaryPending: Bool
) -> SessionActivityPresentation {
    var result = SessionActivityPresentation(
        root: nil,
        watches: watches.rows,
        complete: delegates.complete && jobs.complete && delegates.issues.isEmpty && jobs.issues.isEmpty,
        pending: summaryPending || delegates.read.pending || jobs.read.pending || watches.read.pending,
        issues: delegates.issues + jobs.issues + watches.issues
    )
    guard let context else { return result }
    let rows = delegates.rows
    var nodes: [String: ActivitySessionNode] = [context.ref: ActivitySessionNode(ref: context.ref, sessionId: context.sessionId)]
    func append(_ entry: ActivityEntry, to ref: String) {
        nodes[ref, default: ActivitySessionNode(ref: ref)].entries.append(entry)
    }
    let lineage = resolveDelegateParents(rows, rootRefs: [context.ref])
    var orphaned = false
    // Delegates are placed by index; children are attached once every
    // session's entries are known.
    for (at, row) in rows.enumerated() {
        let entry = ActivityEntry.delegate(ActivityDelegateNode(row))
        if lineage.cyclic.contains(at) { orphaned = true }
        if row.ownerRef == context.ref {
            append(entry, to: context.ref)
        } else if lineage.parentOf[at] != nil, !lineage.cyclic.contains(at) {
            append(entry, to: row.ownerRef)
        } else {
            append(entry, to: context.ref)
            orphaned = true
        }
    }
    for job in jobs.rows {
        let owner: String
        if job.ownerRef == context.ref {
            owner = context.ref
        } else if lineage.byChildRef[job.ownerRef]?.contains(where: { !lineage.cyclic.contains($0) }) == true {
            owner = job.ownerRef
        } else {
            owner = context.ref
            orphaned = true
        }
        if owner == job.ownerRef, nodes[owner]?.sessionId == nil, !job.ownerSessionId.isEmpty {
            nodes[owner, default: ActivitySessionNode(ref: owner)].sessionId = job.ownerSessionId
        }
        append(.job(job), to: owner)
    }
    result.complete = result.complete && !orphaned && context.ancestryKnown
    let cyclicRows = Set(lineage.cyclic.map { delegateKey(rows[$0]) })
    // Builds a node with its delegates' children attached and its counts
    // summed, depth first. `visiting` stops a cycle the lineage missed.
    func build(_ ref: String, visiting: Set<String>) -> ActivitySessionNode {
        var node = nodes[ref] ?? ActivitySessionNode(ref: ref)
        for index in node.entries.indices {
            switch node.entries[index] {
            case .job(let job):
                if !job.terminal {
                    node.counts.active += 1
                } else if isFailedJobOutcome(job.outcome) {
                    node.counts.failed += 1
                } else {
                    node.counts.completed += 1
                }
            case .delegate(var delegateNode):
                let row = delegateNode.delegate
                if !row.terminal {
                    node.counts.active += 1
                } else if isFailedDelegateOutcome(row.outcome) {
                    node.counts.failed += 1
                } else {
                    node.counts.completed += 1
                }
                let childRef = row.childRef
                if childRef != context.ref, !visiting.contains(childRef), !cyclicRows.contains(delegateKey(row)),
                    let child = nodes[childRef], !child.entries.isEmpty
                {
                    let built = build(childRef, visiting: visiting.union([childRef]))
                    delegateNode.child = built
                    node.counts.active += built.counts.active
                    node.counts.failed += built.counts.failed
                    node.counts.completed += built.counts.completed
                }
                node.entries[index] = .delegate(delegateNode)
            }
        }
        node.counts.complete = result.complete
        return node
    }
    result.root = build(context.ref, visiting: [context.ref])
    return result
}

private func delegateKey(_ row: SessionDelegate) -> String {
    "\(row.delegateId)\u{0}\(row.childRef)"
}

/// The delegate, or a delegate somewhere under it, still has work going.
public func delegateHasActiveWork(_ node: ActivityDelegateNode) -> Bool {
    if !node.delegate.terminal { return true }
    guard let child = node.child else { return false }
    return sessionHasActiveWork(child)
}

private func sessionHasActiveWork(_ node: ActivitySessionNode) -> Bool {
    node.counts.active > 0 || node.entries.contains { entry in
        switch entry {
        case .job(let job): !job.terminal
        case .delegate(let delegate): delegateHasActiveWork(delegate)
        }
    }
}

// MARK: Flat list

/// Running, failed or done: an entry's own state, never its children's.
public enum ActivityRowState: Hashable, Sendable, CaseIterable {
    case running, failed, done
}

/// A delegate runs until its run is terminal; a terminal one failed when its
/// outcome (or, with none, its status) says so.
public func subagentState(_ delegate: SessionDelegate) -> ActivityRowState {
    guard delegate.terminal else { return .running }
    let failed = delegate.outcome.isEmpty
        ? isActivityFailure(outcome: "", status: delegate.status)
        : isFailedDelegateOutcome(delegate.outcome)
    return failed ? .failed : .done
}

/// Done because a stop, the parent's or the user's, ended it.
public func endedInStop(_ delegate: SessionDelegate) -> Bool {
    subagentState(delegate) == .done && isStoppedStatus(delegate.outcome.isEmpty ? delegate.status : delegate.outcome)
}

/// A shell job's state: a failed job by its outcome once ended, else by its
/// status; any other ended job is done.
public func shellJobState(_ job: JobActivityJob) -> ActivityRowState {
    let failed = job.terminal ? isFailedJobOutcome(job.outcome) : isActivityFailure(outcome: job.outcome, status: job.status)
    if failed { return .failed }
    return job.terminal ? .done : .running
}

/// The first non-blank line of `text`, trimmed.
func firstLine(_ text: String) -> String {
    text.split(separator: "\n", omittingEmptySubsequences: false)
        .map { $0.trimmingCharacters(in: .whitespaces) }
        .first { !$0.isEmpty } ?? ""
}

/// A delegate's name for a list: its durable name, else its description,
/// else its brief's first line, else its session ref.
public func subagentTitle(_ delegate: SessionDelegate) -> String {
    for candidate in [
        delegate.name.trimmingCharacters(in: .whitespacesAndNewlines),
        delegate.description.trimmingCharacters(in: .whitespacesAndNewlines),
        firstLine(delegate.task),
    ] where !candidate.isEmpty {
        return candidate
    }
    return delegate.childRef
}

/// A shell job's name for a list: its description, else its command's first
/// line, else its id.
public func shellJobTitle(_ job: JobActivityJob) -> String {
    let description = job.description.trimmingCharacters(in: .whitespacesAndNewlines)
    if !description.isEmpty { return description }
    let command = firstLine(job.command)
    return command.isEmpty ? job.jobId : command
}

/// One delegate in the flat Agents list.
public struct SubagentRow: Hashable, Sendable, Identifiable {
    /// The row's key: its child session and delegate id together, the pair
    /// the flat list holds once. A delegate id alone can repeat under two
    /// child sessions.
    public var id: String { "\(delegate.childRef)\u{0}\(delegate.delegateId)" }
    /// What a stop names.
    public var delegateId: String { delegate.delegateId }
    /// The delegate's own session: an ordinary session, opened as one.
    public var childRef: String { delegate.childRef }
    public func transcript(in session: String) -> String? {
        guard isValidTranscriptRef(childRef), childRef != session, childRef != parentRef,
              childRef.prefix(while: { $0 != ":" }) == session.prefix(while: { $0 != ":" }) else { return nil }
        return childRef
    }
    /// The session that started it.
    public var parentRef: String { delegate.ownerRef }
    public var title: String
    public var state: ActivityRowState
    /// Done because a stop ended it.
    public var stopped: Bool
    /// It, or a delegate it started, still works: something a stop can stop.
    public var active: Bool
    /// The title of the delegate that started this one; nil for the
    /// coordinator's own.
    public var parentTitle: String?
    /// How many delegates it sits under in the tree: 0 for the
    /// coordinator's own.
    public var depth = 0
    public var delegate: SessionDelegate
    /// Its place in the tree's depth-first walk: the last sort tiebreak.
    public var order: Int

    /// Running work it waits on in its finalization drain: its own jobs and
    /// open subagents. Zero unless the drain holds the run.
    public var heldByJobs: Int { !delegate.terminal && delegate.drainHeldByJobs ? delegate.runningJobCount : 0 }
    public var heldBySubagents: Int {
        !delegate.terminal && delegate.drainHeldBySubagents ? delegate.runningSubagentCount : 0
    }

    public func timing(now: Date) -> DelegateTiming {
        delegateTiming(delegate, now: now)
    }
}

/// Who ran a shell job.
public enum ShellJobOwner: Hashable, Sendable {
    /// The session the activity was read for.
    case coordinator
    /// A loaded delegate, by its title.
    case subagent(title: String)
    /// A delegate whose row is not loaded.
    case unlisted
}

/// One shell job in the flat Jobs list.
public struct ShellJobRow: Hashable, Sendable, Identifiable {
    /// The row's key: the owning session and job id together, the pair the
    /// flat list holds once.
    public var id: String { "\(job.ownerRef)\u{0}\(job.jobId)" }
    /// The session that owns the job; its output is read through this ref.
    public var ownerRef: String { job.ownerRef }
    public var title: String
    public var owner: ShellJobOwner
    public var state: ActivityRowState
    public var job: JobActivityJob
    public var order: Int

    /// When the job started, when the hub said.
    public var startedAt: Date? { hubDate(job.startedAt) }
}

public enum ActivityListRow: Hashable, Sendable, Identifiable {
    case subagent(SubagentRow)
    case job(ShellJobRow)

    /// Unique across both kinds in one flat list.
    public var id: String {
        switch self {
        case .subagent(let row): "subagent\u{0}\(row.id)"
        case .job(let row): "job\u{0}\(row.id)"
        }
    }

    public var state: ActivityRowState {
        switch self {
        case .subagent(let row): row.state
        case .job(let row): row.state
        }
    }

    var order: Int {
        switch self {
        case .subagent(let row): row.order
        case .job(let row): row.order
        }
    }

    /// When the row entered its state: started while running, else ended.
    var enteredAt: Date? {
        switch self {
        case .subagent(let row):
            hubDate(row.state == .running ? row.delegate.runStartedAt : row.delegate.runEndedAt)
        case .job(let row):
            hubDate(row.state == .running ? row.job.startedAt : row.job.endedAt)
        }
    }
}

/// Every delegate and shell job in the tree, depth first in the tree's own
/// order, each once.
public func flattenActivity(_ root: ActivitySessionNode) -> [ActivityListRow] {
    var rows: [ActivityListRow] = []
    var seenDelegates: Set<String> = []
    var seenJobs: Set<String> = []
    func visit(_ session: ActivitySessionNode, parentTitle: String?, depth: Int) {
        for entry in session.entries {
            switch entry {
            case .job(let job):
                guard seenJobs.insert("\(job.ownerRef)\u{0}\(job.jobId)").inserted else { continue }
                let owner: ShellJobOwner = if let parentTitle {
                    .subagent(title: parentTitle)
                } else if job.ownerRef == root.ref {
                    .coordinator
                } else {
                    .unlisted
                }
                rows.append(.job(ShellJobRow(
                    title: shellJobTitle(job), owner: owner, state: shellJobState(job), job: job, order: rows.count
                )))
            case .delegate(let node):
                let delegate = node.delegate
                guard seenDelegates.insert("\(delegate.childRef)\u{0}\(delegate.delegateId)").inserted else { continue }
                let title = subagentTitle(delegate)
                rows.append(.subagent(SubagentRow(
                    title: title, state: subagentState(delegate), stopped: endedInStop(delegate),
                    active: delegateHasActiveWork(node), parentTitle: parentTitle, depth: depth,
                    delegate: delegate, order: rows.count
                )))
                if let child = node.child { visit(child, parentTitle: title, depth: depth + 1) }
            }
        }
    }
    visit(root, parentTitle: nil, depth: 0)
    return rows
}

/// Loaded delegate branches that need attention, followed by routine history.
public struct DelegateTriage: Sendable {
    public let priority: [SubagentRow]
    public let finished: [SubagentRow]

    public init(_ root: ActivitySessionNode) {
        let rows = flattenActivity(root).compactMap { entry -> SubagentRow? in
            if case .subagent(let row) = entry { return row }
            return nil
        }
        var roots: [Int] = []
        var children = Array(repeating: [Int](), count: rows.count)
        var ancestors: [Int] = []
        for (index, row) in rows.enumerated() {
            while ancestors.count > row.depth { ancestors.removeLast() }
            if let parent = ancestors.last {
                children[parent].append(index)
            } else {
                roots.append(index)
            }
            ancestors.append(index)
        }

        // Propagate a descendant's priority through every visible ancestor.
        var rank = rows.map { $0.state == .failed ? 2 : ($0.active ? 1 : 0) }
        for index in rows.indices.reversed() {
            rank[index] = max(rank[index], children[index].map { rank[$0] }.max() ?? 0)
        }
        var prioritized: [SubagentRow] = []
        func visit(_ siblings: [Int]) {
            for index in siblings.filter({ rank[$0] > 0 }).sorted(by: { rank[$0] > rank[$1] }) {
                prioritized.append(rows[index])
                visit(children[index])
            }
        }
        visit(roots)
        priority = prioritized
        finished = rows.indices.filter { rank[$0] == 0 }.map { rows[$0] }
    }
}

/// One section of the flat list: every row in one state.
public struct ActivitySection: Hashable, Sendable, Identifiable {
    public var state: ActivityRowState
    public var rows: [ActivityListRow]

    public var id: ActivityRowState { state }
}

/// Failed, then running, then done (the order the reference renders), each
/// present even when empty; each newest first by when it entered its state,
/// rows with no time last, walk order breaking ties.
public func orderedActivitySections(_ rows: [ActivityListRow]) -> [ActivitySection] {
    [ActivityRowState.failed, .running, .done].map { state in
        ActivitySection(
            state: state,
            rows: rows.filter { $0.state == state }.sorted { a, b in
                switch (a.enteredAt, b.enteredAt) {
                case (let left?, let right?) where left != right: left > right
                case (.some, nil): true
                case (nil, .some): false
                default: a.order < b.order
                }
            }
        )
    }
}

/// The same sections keyed by state. `orderedActivitySections` carries the
/// order they render in.
public func activitySections(_ rows: [ActivityListRow]) -> [ActivityRowState: [ActivityListRow]] {
    Dictionary(uniqueKeysWithValues: orderedActivitySections(rows).map { ($0.state, $0.rows) })
}

/// The summary's counts added across resources, or nil while any is unknown.
public struct ActivityTally: Hashable, Sendable {
    public var total = 0
    public var running = 0
    public var failed = 0
    public var done = 0

    public init?(_ counts: SessionActivityCounts...) {
        guard counts.allSatisfy(\.known) else { return nil }
        for count in counts {
            total += count.total
            running += count.active
            failed += count.failed
            done += count.completed
        }
    }
}

// MARK: Watches

/// One watch, as facts.
public struct WatchRow: Hashable, Sendable {
    public var watch: SessionWatch
    /// The receiver and watch id together: a watch id alone can repeat.
    public var id: String { "\(watch.receiverRef)\u{0}\(watch.watch.id)" }
    /// The note a person wrote, when there is one.
    public var note: String? {
        let note = watch.watch.note.trimmingCharacters(in: .whitespacesAndNewlines)
        return note.isEmpty ? nil : note
    }
    /// What the watch watches.
    public let subject: WatchSubject
    /// The pattern the watch waits for in the output, when it has one.
    public var outputMatch: String? {
        let match = watch.watch.outputMatch.trimmingCharacters(in: .whitespacesAndNewlines)
        return match.isEmpty ? nil : match
    }
    public var armed: Bool { watch.state == .armed }
    public var deliveries: Int { watch.watch.deliveries }
    public var createdAt: Date? { hubDate(watch.watch.createdAt) }
    /// Delivery instants that parse, oldest first.
    public var deliveryTimes: [Date] { watch.watch.deliveryTimes.compactMap(hubDate).sorted() }

    /// `jobs` and `delegates` are the loaded rows a watch's source may name.
    public init(_ watch: SessionWatch, jobs: [JobActivityJob] = [], delegates: [SessionDelegate] = []) {
        self.watch = watch
        let info = watch.watch
        // The hub leaves `source` empty on older watches; `target` then
        // carries "self" for the session's own.
        subject = WatchSubject(source: info.source.isEmpty ? info.target : info.source, jobs: jobs, delegates: delegates)
    }
}

/// Whom a watch notifies, as the person knows it. Never a raw reference: a
/// receiver the app cannot name has no recipient.
public enum WatchRecipient: Hashable, Sendable {
    /// The session the page is about.
    case thisSession
    /// Another session, by the title a store already loaded gives it.
    case session(title: String)

    /// `shownRef` is the session the page is about. `knownTitle` looks a
    /// session up in stores already loaded, with no hub call; a title that
    /// is blank or only the reference again does not name it.
    public init?(receiverRef: String, shownRef: String, knownTitle: (String) -> String?) {
        guard !receiverRef.isEmpty else { return nil }
        if receiverRef == shownRef {
            self = .thisSession
            return
        }
        guard let title = knownTitle(receiverRef)?.trimmingCharacters(in: .whitespacesAndNewlines),
              !title.isEmpty, title != receiverRef
        else { return nil }
        self = .session(title: title)
    }
}

/// What a watch watches, in the facts the hub gave. Never a watch's own id.
public enum WatchSubject: Hashable, Sendable {
    case job(title: String)
    case agent(title: String)
    /// The session the watch belongs to.
    case thisSession
    case parentSession
    /// A job or agent the loaded rows do not include.
    case unlistedJobOrAgent
    case unknown

    /// `source` is a watch's source: a job or delegate id, `self`, `parent`,
    /// or empty. `jobs` and `delegates` are the loaded rows it may name.
    public init(source: String, jobs: [JobActivityJob], delegates: [SessionDelegate]) {
        if let job = jobs.first(where: { $0.jobId == source }) {
            self = .job(title: shellJobTitle(job))
        } else if let delegate = delegates.first(where: { $0.delegateId == source }) {
            self = .agent(title: subagentTitle(delegate))
        } else {
            switch source {
            case "": self = .unknown
            case "self": self = .thisSession
            case "parent": self = .parentSession
            default: self = .unlistedJobOrAgent
            }
        }
    }
}
