import AppWireTypes
import Foundation
import Observation

public enum OverviewSection: String, CaseIterable, Hashable, Sendable {
    case info, agents, jobs, watches, tasks, links, notes
}

/// A sheet the app presents over the Board or a conversation.
public enum AppSheet: Hashable, Identifiable, Sendable {
    case newSession
    case sharedItems
    case overview(ref: String, section: OverviewSection? = nil, boardRow: NavigationSessionSummary? = nil)
    case settings
    /// Pairing with another hub.
    case addHub

    public var id: Self { self }
}

/// The session and working directory captured when the reader opens its files.
public struct FileWorkspace: Hashable, Sendable {
    public let ref: String
    public let cwd: String
    private let sessionID: String

    public init?(_ model: ThreadModel?) {
        guard let model, model.cwd.hasPrefix("/"), !model.imageSessionId.isEmpty else { return nil }
        ref = model.ref
        cwd = model.cwd
        sessionID = model.imageSessionId
    }
}

/// Something pushed inside a conversation's own stack.
public enum ConversationPush: Hashable, Sendable {
    case session(ref: String)
    /// A delegate's conversation, by the child session's qualified ref.
    case delegate(ref: String)
    /// A shell job's live log. `ownerRef` is the session that owns the job,
    /// which its output is read through.
    case jobLog(ownerRef: String, jobId: String)
    /// What one tool call did. `ref` is the session whose transcript holds
    /// the call, and `rowKey` is the call's `TranscriptRow.key`.
    case evidence(ref: String, rowKey: String)
    case files(FileWorkspace, directory: String = "")
    case document(WorkingFile)
    /// The ids a launch recorded. `ref` is the session whose transcript
    /// holds the launch.
    case identifiers(ref: String, fields: [String: JSONValue])

    fileprivate var conversationRef: String? {
        switch self {
        case .session(let ref), .delegate(let ref): ref
        default: nil
        }
    }
}

/// Categories and the items they open share the inspector's navigation stack.
public enum InspectorPage: Hashable, Sendable {
    case task(ref: String, id: Int)
    /// `watchedJob` is the job a notification said the watch watches, and
    /// `note` the note it carried, for when the hub no longer lists the
    /// watch.
    case watch(ref: String, id: String, recorded: WatchToolResult? = nil, watchedJob: String? = nil, note: String? = nil)
    case overview(ref: String, section: OverviewSection?, taskID: Int? = nil)
    case sessionCommand(ref: String, command: SessionCommand)
    case conversation(ConversationPush)

    /// The resumed conversation has its own job IDs, transcript rows, and working files.
    fileprivate func followingResume(from source: String, to destination: String) -> Self? {
        switch self {
        case .task(let ref, _) where ref == source: nil
        case .watch(let ref, _, _, _, _) where ref == source: nil
        case let .conversation(.session(ref)): .conversation(.session(ref: ref == source ? destination : ref))
        case let .overview(ref, section, taskID):
            .overview(ref: ref == source ? destination : ref, section: section, taskID: ref == source ? nil : taskID)
        case .sessionCommand(let ref, _) where ref == source: nil
        case let .conversation(.delegate(ref)): .conversation(.delegate(ref: ref == source ? destination : ref))
        case let .conversation(.jobLog(ref, _)) where ref == source: nil
        case let .conversation(.evidence(ref, _)) where ref == source: nil
        case let .conversation(.files(workspace, _)) where workspace.ref == source: nil
        case let .conversation(.document(file)) where file.ref == source: nil
        case let .conversation(.identifiers(ref, _)) where ref == source: nil
        default: self
        }
    }
}

/// Where the person is in the app: the selected session, the sheet over it,
/// and what is pushed inside the conversation.
///
/// It is a model so that a fold, a rotation or a rebuilt scene changes
/// nothing but geometry: the views bind to it and hold no navigation state
/// of their own.
@MainActor
@Observable
public final class AppRouter {
    private var selection: String?
    /// A Board approval summary asks the selected transcript to reveal its live request.
    public private(set) var pendingApprovalReveal: String?
    public var inspectorPath: [InspectorPage] = [] {
        didSet { if inspectorPath != oldValue { unresolvedAgentID = nil } }
    }
    /// Identifies the card that brought the reader to Agents when the hub could not locate its transcript.
    public internal(set) var unresolvedAgentID: String?

    /// The sheet on show, if any. One sheet at a time: presenting another
    /// replaces it.
    public var sheet: AppSheet? {
        didSet {
            unresolvedAgentID = nil
            if case .overview = oldValue, sheet == nil { inspectorPath = [] }
        }
    }
    /// What is pushed inside the selected conversation, oldest first.
    public var path: [ConversationPush] = []

    /// A wide window can show the final document beside the stack that opened it.
    /// Both presentations share the path, including across a fold or rotation.
    public var allowsSideDocument = false
    public var sideDocument: WorkingFile? {
        guard allowsSideDocument, case .document(let file) = path.last else { return nil }
        return file
    }

    public var conversationStack: [ConversationPush] {
        get { sideDocument == nil ? path : Array(path.dropLast()) }
        set { if newValue != conversationStack { path = newValue } }
    }

    /// The transcript currently on screen. A note, task or evidence page
    /// can link to its own session even when that session is selected below.
    public var visibleConversation: String? {
        if case .overview = sheet {
            guard case .conversation(let push) = inspectorPath.last else { return nil }
            return push.conversationRef
        }
        guard let push = conversationStack.last else { return selectedSession }
        return push.conversationRef
    }

    /// Called with the new selection whenever it changes, before anything
    /// reads it back. The app model opens the session's scope here.
    @ObservationIgnored public var selectionChanged: (@MainActor (String?) -> Void)?

    public init() {}

    /// The ref of the session whose conversation is open; nil shows the
    /// Board alone. Selecting another session clears what was pushed inside
    /// the last one.
    public var selectedSession: String? {
        get { selection }
        set {
            guard newValue != selection else { return }
            selection = newValue
            pendingApprovalReveal = nil
            path = []
            if case .overview = sheet { sheet = nil }
            selectionChanged?(newValue)
        }
    }

    /// Opens a session's conversation.
    public func open(_ ref: String) {
        pendingApprovalReveal = nil
        if ref == selection, case .overview = sheet {
            dismissSheet()
            path = []
        }
        selectedSession = ref
    }

    /// Opens `ref`'s conversation. When `ref` is the session already
    /// selected beneath what is pushed inside it, that push pops instead,
    /// so the selected conversation shows again — the triage control's way
    /// back to the session a link led out of. Under the overview sheet the
    /// pushed conversation lives in the inspector, and `open` already drops
    /// the sheet for the session it has selected.
    public func openOrPop(to ref: String) {
        if ref == selectedSession, visibleConversation != ref {
            if case .overview = sheet {
                open(ref)
                return
            }
            pendingApprovalReveal = nil
            conversationStack = []
            return
        }
        open(ref)
    }

    /// Opens the owning conversation at a pending approval, once its thread is read.
    public func openApproval(_ ref: String) {
        open(ref)
        path = []
        pendingApprovalReveal = ref
    }

    /// Consumes the Board's request when the selected transcript can handle it.
    public func consumeApprovalReveal(for ref: String) {
        if pendingApprovalReveal == ref { pendingApprovalReveal = nil }
    }

    func followResume(from source: String, to destination: String) {
        let activeSheet = sheet
        let inspectedPages = inspectorPath
        if selectedSession == source {
            let inspected = path
            selectedSession = destination
            if inspected.first?.conversationRef != nil { path = inspected }
        } else if let index = path.lastIndex(where: { $0.conversationRef == source }) {
            if case .session = path[index] { path[index] = .session(ref: destination) }
            else { path[index] = .delegate(ref: destination) }
            if index + 1 < path.count {
                if path[index + 1].conversationRef == nil { path.removeSubrange((index + 1)...) }
            }
        }
        if case let .overview(ref, section, boardRow) = activeSheet {
            sheet = .overview(ref: ref == source ? destination : ref, section: section, boardRow: boardRow)
            var pages: [InspectorPage] = []
            for page in inspectedPages {
                guard let resumed = page.followingResume(from: source, to: destination) else { break }
                pages.append(resumed)
            }
            inspectorPath = pages
        }
    }

    /// Goes back to the Board.
    public func closeConversation() {
        selectedSession = nil
    }

    /// Closes the selected conversation when the deletion result names it,
    /// by the selected ref or the local-qualified form of a daemon ID.
    public func closeConversation(ifDeleted ids: [String]) {
        guard let ref = selectedSession,
              ids.contains(where: { $0 == ref || "local:\($0)" == ref })
        else { return }
        closeConversation()
    }

    public func present(_ destination: AppSheet) {
        if case let .overview(ref, section, _) = destination {
            if case .overview = sheet {
                inspectorPath.append(.overview(ref: ref, section: section))
                return
            }
            inspectorPath = section.map { [.overview(ref: ref, section: $0)] } ?? []
        } else {
            inspectorPath = []
        }
        sheet = destination
    }

    public func dismissSheet() {
        sheet = nil
    }

    /// Pushes onto the visible stack so Back returns to the actual source view.
    public func push(_ push: ConversationPush, fromBoard source: String? = nil) {
        if let source {
            open(source)
            path = []
        }
        if case .overview = sheet {
            inspectorPath.append(.conversation(push))
        } else {
            sheet = nil
            if sideDocument != nil { path.removeLast() }
            path.append(push)
        }
    }

    /// Drops the departing hub's routes. The device's share chooser can
    /// outlive them when the person picks a destination hub inside it.
    public func reset(keepingShareChooser: Bool = false) {
        if !keepingShareChooser || sheet != .sharedItems { sheet = nil }
        selectedSession = nil
        path = []
    }
}
