import AppWire
import AppWireTypes
import Foundation
import Observation

/// A hub's confirmed defaults, the phone's live override, and edits awaiting
/// Save have separate lifetimes. Only a confirmed default can affect another
/// device, and only a compare-and-swap against the edited revision can set it.
@Observable @MainActor
public final class TranscriptDisplayStore {
    private struct Draft: Codable, Equatable {
        var config: TranscriptDisplayConfig
        var base: TranscriptDisplayDefault
        var submitted = false
    }
    private struct Saved: Codable {
        var defaults: [TranscriptViewportClass: TranscriptDisplayDefault] = [:]
        var drafts: [TranscriptViewportClass: Draft] = [:]
        var local: TranscriptDisplayConfig?
        var choseLocal = false
    }
    private let session: HubSession
    private let settings: AppSettings
    private let persistence: any Persistence
    private let key: String
    private var saved: Saved
    private var confirmedThisConnection = false
    public private(set) var readFailed = false
    public private(set) var storageFailed = false
    public private(set) var unreadable = false
    public private(set) var failed: Set<TranscriptViewportClass> = []
    /// Rises with every change this phone's own Settings make to what it
    /// shows. A conversation being read takes a new `effective` level only
    /// when this has moved; a default that arrives from the hub alone waits.
    public private(set) var phoneChanges = 0
    /// Rises with every change this phone's own Settings make that changes
    /// `effective`. It is saved, so what a conversation's reader opened
    /// learns after a relaunch that the phone changed the level since.
    public private(set) var phoneLevelChanges = 0
    public private(set) var saving: Set<TranscriptViewportClass> = []
    @ObservationIgnored private var read: Task<Void, Never>?
    @ObservationIgnored private var writes: [TranscriptViewportClass: Task<Void, Never>] = [:]
    @ObservationIgnored private var stop: (@MainActor () -> Void)?
    @ObservationIgnored private var learnedHere: Set<TranscriptViewportClass> = []

    init(session: HubSession, settings: AppSettings, persistence: any Persistence) {
        self.session = session
        self.settings = settings
        self.persistence = persistence
        key = "transcriptDisplay.\(session.hub.id.uuidString.lowercased())"
        do { saved = try persistence.load(Saved.self, forKey: key) ?? Saved() }
        catch { saved = Saved(); storageFailed = true; unreadable = true }
        phoneLevelChanges = (try? persistence.load(Int.self, forKey: levelChangesKey)) ?? 0
    }

    private var levelChangesKey: String { key + ".phoneLevelChanges" }

    /// Counts a change made in this phone's Settings, which shows the level
    /// it leaves at once, and whether it changed the level from `before`.
    /// Callers change the level first: a conversation in front must show
    /// the new level before it sees the count (`TranscriptPresentation.arrange`).
    private func changedOnThisPhone(from before: TranscriptDisplayConfig) {
        phoneChanges += 1
        guard effective != before else { return }
        phoneLevelChanges += 1
        try? persistence.save(phoneLevelChanges, forKey: levelChangesKey)
    }

    public var local: TranscriptDisplayConfig? { saved.choseLocal ? saved.local : settings.transcriptOverride }
    /// This phone's own level, else the mobile default it saved that is
    /// still on its way to the hub, else the hub's confirmed mobile default.
    /// A save the hub refused, or one another device's default overtook,
    /// stays a draft in Settings and is not shown.
    public var effective: TranscriptDisplayConfig {
        local ?? submittedDraft(.mobile) ?? confirmed(.mobile).config
    }
    private func submittedDraft(_ layout: TranscriptViewportClass) -> TranscriptDisplayConfig? {
        guard let draft = saved.drafts[layout], draft.submitted,
              !failed.contains(layout), !conflicted(layout) else { return nil }
        return draft.config
    }
    public var unsupported: Bool { session.isConnectionReady && !session.features.transcriptDisplaySettings }
    public var online: Bool { session.isConnectionReady && session.features.transcriptDisplaySettings && confirmedThisConnection }

    public func confirmed(_ layout: TranscriptViewportClass) -> TranscriptDisplayDefault {
        saved.defaults[layout] ?? TranscriptDisplayDefault(config: layout == .desktop ? .tools : .intent)
    }
    public func draft(_ layout: TranscriptViewportClass) -> TranscriptDisplayConfig? { saved.drafts[layout]?.config }
    public func waitingToSave(_ layout: TranscriptViewportClass) -> Bool {
        !online && !conflicted(layout) && !failed.contains(layout) && saved.drafts[layout]?.submitted == true
    }
    public func conflicted(_ layout: TranscriptViewportClass) -> Bool {
        guard let draft = saved.drafts[layout] else { return false }
        return draft.base != confirmed(layout)
    }
    public func setLocal(_ value: TranscriptDisplayConfig?) {
        let before = effective
        saved.choseLocal = true
        saved.local = value
        changedOnThisPhone(from: before)
        persist()
    }
    public func edit(_ layout: TranscriptViewportClass, _ value: TranscriptDisplayConfig) {
        guard !saving.contains(layout) else { return }
        let before = effective
        let base = saved.drafts[layout]?.base ?? confirmed(layout)
        saved.drafts[layout] = value == confirmed(layout).config ? nil : Draft(config: value, base: base)
        failed.remove(layout)
        // An edit that takes the place of a default waiting to save changes
        // what the phone shows.
        if effective != before { changedOnThisPhone(from: before) }
        persist()
    }
    public func discard(_ layout: TranscriptViewportClass) {
        guard !saving.contains(layout) else { return }
        let before = effective
        saved.drafts[layout] = nil
        failed.remove(layout)
        if layout == .mobile { changedOnThisPhone(from: before) }
        persist()
    }

    /// Replacing an unreadable record can discard an edit that has not
    /// reached the hub. Only a reader who accepts that loss can replace it.
    public func replaceUnreadableSettings() {
        guard unreadable else { return }
        unreadable = false
        if !persist() { unreadable = true }
    }
    public func save(_ layout: TranscriptViewportClass, replacingConflict: Bool = false) {
        guard !unsupported, !saving.contains(layout), var draft = saved.drafts[layout] else { return }
        guard !conflicted(layout) || replacingConflict else { return }
        let before = effective
        if replacingConflict { draft.base = confirmed(layout) }
        draft.submitted = true
        saved.drafts[layout] = draft
        failed.remove(layout)
        if layout == .mobile { changedOnThisPhone(from: before) }
        if persist() { sendIfReady(layout) }
    }

    func start() {
        stop = session.listen { [weak self] event in
            guard let self else { return }
            switch event {
            case .connected:
                learnedHere.removeAll()
                confirmedThisConnection = false
                refresh()
            case .missed:
                confirmedThisConnection = false
                refresh()
            case .notification(let notice):
                if let change = try? notice.params(as: .evenerSettingsTranscriptDisplayChanged),
                   notice.generation == session.generation {
                    accept(change.layout, TranscriptDisplayDefault(revision: change.revision, config: change.config))
                }
            }
        }
    }

    public func refresh() {
        read?.cancel()
        guard session.isConnectionReady, !unsupported else { return }
        let generation = session.generation
        read = Task { [weak self] in
            guard let self else { return }
            var failures = 0
            while !Task.isCancelled, session.generation == generation, session.isConnectionReady {
                do {
                    let pair = try await session.call(.evenerSettingsTranscriptDisplayGet, NoParams())
                    guard !Task.isCancelled, session.generation == generation else { return }
                    guard pair.desktop.config.valid && pair.mobile.config.valid else { throw DisplayError.invalid }
                    accept(.desktop, pair.desktop)
                    accept(.mobile, pair.mobile)
                    confirmedThisConnection = true
                    readFailed = false
                    for layout in TranscriptViewportClass.allKnown { sendIfReady(layout) }
                    return
                } catch {
                    guard !Task.isCancelled, session.generation == generation else { return }
                    readFailed = true
                    failures += 1
                    do { try await session.clock.sleep(for: RetryBackoff.delay(afterFailures: failures)) } catch { return }
                }
            }
        }
    }

    private func sendIfReady(_ layout: TranscriptViewportClass) {
        guard online, !storageFailed, !saving.contains(layout), !conflicted(layout), !failed.contains(layout),
              let draft = saved.drafts[layout], draft.submitted else { return }
        saving.insert(layout)
        let generation = session.generation
        writes[layout] = Task { [weak self] in
            guard let self else { return }
            defer {
                saving.remove(layout)
                writes[layout] = nil
                if session.generation != generation && !Task.isCancelled { sendIfReady(layout) }
            }
            do {
                let result = try await session.call(.evenerSettingsTranscriptDisplayPatch,
                    TranscriptDisplayDefaultsPatchParams(layout: layout, expectedRevision: draft.base.revision, config: draft.config))
                guard !Task.isCancelled, generation == session.generation else { return }
                guard result.layout == layout, result.config.valid, result.revision >= draft.base.revision else { throw DisplayError.invalid }
                accept(layout, TranscriptDisplayDefault(revision: result.revision, config: result.config))
                if saved.drafts[layout] != nil { failed.insert(layout) }
            } catch {
                guard !Task.isCancelled, generation == session.generation else { return }
                if let wire = error as? WireCallError {
                    if wire.evenerErrorInfo == ErrorInfo.transcriptDisplayPostApply.rawValue,
                       let applied = try? wire.data?.decode(TranscriptDisplayPostApplyData.self), applied.layout == layout {
                        accept(layout, applied.applied)
                    } else if wire.evenerErrorInfo == ErrorInfo.conflict.rawValue,
                              let conflict = try? wire.data?.decode(TranscriptDisplayConflictData.self), conflict.layout == layout {
                        accept(layout, conflict.current)
                    }
                }
                if saved.drafts[layout] != nil {
                    // A lost reply is reconciled by GET. Replaying the same
                    // compare-and-swap is safe only if the base still matches.
                    if !(error is HubConnectionError) { failed.insert(layout) }
                    refresh()
                }
            }
        }
    }

    private func accept(_ layout: TranscriptViewportClass, _ incoming: TranscriptDisplayDefault) {
        guard TranscriptViewportClass.allKnown.contains(layout), incoming.config.valid else { return }
        let previous = confirmed(layout)
        guard !learnedHere.contains(layout) || incoming == previous || incoming.revision > previous.revision else { return }
        learnedHere.insert(layout)
        saved.defaults[layout] = incoming
        if let draft = saved.drafts[layout], draft.config == incoming.config {
            saved.drafts[layout] = nil
            failed.remove(layout)
        }
        persist()
    }
    @discardableResult private func persist() -> Bool {
        guard !unreadable else { return false }
        do { try persistence.save(saved, forKey: key); storageFailed = false; return true }
        catch { storageFailed = true; return false }
    }
    func close() {
        stop?()
        stop = nil
        read?.cancel()
        for task in writes.values { task.cancel() }
    }
    private enum DisplayError: Error { case invalid }
}
