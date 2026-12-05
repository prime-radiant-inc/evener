import AppWire
import AppWireTypes
import Foundation
import Observation

/// Your note on a session, and the session's goal and link writes. Port of
/// mobile-native/src/session/sessionNotes.ts NotesController.
///
/// Saving is a direct `notes/human/set`. A note that has not reached the hub
/// is kept in `persistence` until it does, and a controller opened later for
/// the same session starts from it.
@MainActor
@Observable
public final class NotesController {
    public enum Phase: Hashable, Sendable {
        /// Nothing unsaved.
        case clean
        case editing
        /// Leaving the field armed a save `saveAfterBlur` from then.
        case scheduled
        case saving
        /// This controller's save was confirmed.
        case saved
        /// The note could not be saved yet; it is kept on this device.
        case failed
    }

    public struct SaveOutcome: Hashable, Sendable {
        public var saved: Bool
        /// The save woke an agent that was not in a turn.
        public var woke: Bool
    }

    public enum LinkRemoval: Hashable, Sendable {
        case removed
        /// No live instance to address yet; nothing was sent.
        case noInstance
        case failed(ActivityFailure)
    }

    /// agent/session_notes.go clamps a note to 1,000 runes; the editor stops
    /// there so nothing is clipped silently.
    public static let noteLimit = 1000
    /// Leaving the field saves this long afterward, as the web does.
    public static let saveAfterBlur: Duration = .seconds(10)
    /// How long after the last keystroke the draft is written down.
    public static let draftWriteDebounce: Duration = .milliseconds(500)

    public let ref: String
    public private(set) var text: String
    public private(set) var phase: Phase

    @ObservationIgnored private let hub: any ActivityHub
    @ObservationIgnored private let persistence: any Persistence
    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored private let draftsKey: String
    @ObservationIgnored private let instanceId: () -> String?
    @ObservationIgnored private let savedNote: () -> String
    @ObservationIgnored private let working: () -> Bool
    @ObservationIgnored private let writable: () -> Bool
    @ObservationIgnored private var timer: Task<Void, Never>?
    @ObservationIgnored private var draftTimer: Task<Void, Never>?
    @ObservationIgnored private var draftValue: String?
    /// The notes this save chain has sent. A hub value among them is the
    /// chain's own echo, even a late one, not a third writer's.
    @ObservationIgnored private var chainSent: [String] = []
    @ObservationIgnored private var saving: Task<SaveOutcome, Never>?
    @ObservationIgnored private var unansweredRequest: NotesHumanSetParams?
    @ObservationIgnored private var failedInstance: String?
    @ObservationIgnored private var previousTarget: SaveTarget?

    private struct SaveTarget: Equatable {
        let generation: Int
        let instance: String
    }

    private var readyTarget: SaveTarget? {
        guard hub.isConnected, writable(), let instance = instanceId(), !instance.isEmpty else { return nil }
        return SaveTarget(generation: hub.generation, instance: instance)
    }

    /// - Parameters:
    ///   - hubId: scopes the kept drafts to one hub.
    ///   - instanceId: the live session's instance id, read at each request.
    ///   - savedNote: your note as the hub last reported it.
    ///   - working: whether a turn is running, read at each save.
    ///   - writable: whether the session takes notes now; while it does not,
    ///     nothing is sent and the note stays on this device.
    public init(
        hub: any ActivityHub,
        persistence: any Persistence,
        clock: any SessionClock,
        hubId: String,
        ref: String,
        instanceId: @escaping () -> String?,
        savedNote: @escaping () -> String,
        working: @escaping () -> Bool,
        writable: @escaping () -> Bool
    ) {
        self.hub = hub
        self.persistence = persistence
        self.clock = clock
        self.ref = ref
        self.draftsKey = "note-drafts/\(hubId)"
        self.instanceId = instanceId
        self.savedNote = savedNote
        self.working = working
        self.writable = writable
        let kept = (try? persistence.load([String: String].self, forKey: draftsKey))?[ref]
        if let kept {
            text = kept
            phase = .failed
        } else {
            text = savedNote()
            phase = .clean
        }
        previousTarget = readyTarget
    }

    /// The hub's note changed: follow it, unless text here is unconfirmed.
    public func sync() {
        let target = readyTarget
        if target != previousTarget {
            previousTarget = target
            if let target, phase == .failed || saving != nil {
                Task { [weak self] in
                    guard let self else { return }
                    if let saving { _ = await saving.value }
                    guard readyTarget == target else { return }
                    await retryKeptNote()
                }
            }
        }
        let hub = savedNote()
        if phase == .editing || phase == .scheduled, hub == text {
            clearDraft()
            cancelTimer()
            publish(hub, .clean)
            return
        }
        guard phase == .clean || phase == .saved else { return }
        // A note this controller did not save makes "saved" stale.
        if hub != text { publish(hub, .clean) }
    }

    public func edit(_ newText: String) {
        cancelTimer()
        let clipped = Self.fitting(newText, replacing: text)
        if clipped == savedNote() {
            clearDraft()
            publish(clipped, .clean)
            return
        }
        scheduleDraft(clipped)
        publish(clipped, .editing)
    }

    /// `newText` held to the limit, counted in Unicode scalars as the daemon
    /// clamps by runes. An edit is the text kept from `old` at each end with
    /// something new between; only the new part is shortened, so typing or
    /// pasting into a full note never pushes the note's end off.
    static func fitting(_ newText: String, replacing old: String) -> String {
        let new = Array(newText.unicodeScalars)
        guard new.count > noteLimit else { return newText }
        let before = Array(old.unicodeScalars)
        var kept = 0
        while kept < min(new.count, before.count), new[kept] == before[kept] { kept += 1 }
        var tail = 0
        while tail < min(new.count, before.count) - kept,
            new[new.count - 1 - tail] == before[before.count - 1 - tail]
        {
            tail += 1
        }
        let room = max(0, noteLimit - kept - tail)
        let inserted = new[kept..<(new.count - tail)].prefix(room)
        let fitted = Array(new[..<kept] + inserted + new[(new.count - tail)...]).prefix(noteLimit)
        var scalars = String.UnicodeScalarView()
        scalars.append(contentsOf: fitted)
        return String(scalars)
    }

    /// Returning to the field cancels a scheduled save.
    public func focus() {
        guard phase == .scheduled else { return }
        cancelTimer()
        publish(text, .editing)
    }

    public func blur() {
        writeDraft()
        guard unsaved() else {
            clearDraft()
            return
        }
        cancelTimer()
        timer = Task { [weak self, clock] in
            do {
                try await clock.sleep(for: Self.saveAfterBlur)
            } catch {
                return
            }
            guard let self, !Task.isCancelled else { return }
            self.timer = nil
            _ = await self.flush()
        }
        publish(text, .scheduled)
    }

    /// Opening Notes or reconnecting retries a kept save without submitting an active edit.
    public func retryKeptNote() async {
        guard phase == .failed, readyTarget != nil else { return }
        _ = await flush()
    }

    /// Saves now, if anything is unsaved.
    @discardableResult
    public func flush() async -> SaveOutcome {
        cancelTimer()
        writeDraft()
        let nothing = SaveOutcome(saved: false, woke: false)
        guard unsaved() else {
            clearDraft()
            if phase == .editing || phase == .scheduled { publish(text, .clean) }
            return nothing
        }
        guard writable() else {
            if phase == .scheduled { publish(text, .editing) }
            return nothing
        }
        if phase == .failed, let failedInstance, failedInstance != instanceId() { return nothing }
        if let saving { return await saving.value }
        let task = Task { [weak self] () -> SaveOutcome in
            guard let self else { return nothing }
            let outcome = await self.saveUntilClean()
            self.saving = nil
            return outcome
        }
        saving = task
        return await task.value
    }

    /// Writes down a draft still waiting on its debounce. Call when the
    /// owner goes away.
    public func dispose() {
        cancelTimer()
        writeDraft()
    }

    /// Removes a link from the session's notes.
    public func removeLink(_ id: String) async -> LinkRemoval {
        guard let instanceId = instanceId() else { return .noInstance }
        do {
            _ = try await hub.call(
                .urlsRemove,
                UrlsRemoveParams(
                    ref: ref, clientMutationId: ClientMutationID.make(), expectedInstanceId: instanceId, id: id
                )
            )
            return .removed
        } catch {
            return .failed(ActivityFailure(error))
        }
    }

    /// Sets the session's goal, or clears it with an empty objective. Returns
    /// whether the hub started work on it.
    public func setGoal(_ objective: String) async throws -> Bool {
        try await hub.call(.goalSet, GoalSetParams(ref: ref, objective: objective)).started
    }

    // MARK: Saving

    /// Saves while text typed during a save leaves something newer unsaved;
    /// stops the moment a save fails.
    private func saveUntilClean() async -> SaveOutcome {
        chainSent = []
        var outcome = await save()
        while outcome.saved, phase == .editing, writable() { outcome = await save() }
        return outcome
    }

    private func unsaved() -> Bool {
        if phase == .failed { return true }
        // A confirmed save is trusted until the hub's echo catches up.
        if phase == .clean || phase == .saved { return false }
        return text != savedNote()
    }

    private func save() async -> SaveOutcome {
        let sending = text
        guard let instanceId = instanceId() else {
            storeDraft(text)
            publish(text, .failed)
            return SaveOutcome(saved: false, woke: false)
        }
        let wasWorking = working()
        // A different hub note at settle time that is neither this nor one the
        // chain sent is a third writer's.
        let startedHubNote = savedNote()
        publish(text, .saving)
        let request: NotesHumanSetParams
        if let unansweredRequest, unansweredRequest.note == sending, unansweredRequest.expectedInstanceId == instanceId {
            request = unansweredRequest
        } else {
            request = NotesHumanSetParams(
                ref: ref, clientMutationId: ClientMutationID.make(), expectedInstanceId: instanceId, note: sending)
        }
        do {
            let response = try await hub.call(.notesHumanSet, request)
            unansweredRequest = nil
            failedInstance = nil
            chainSent.append(response.note)
            if text == sending {
                clearDraft()
                let hub = savedNote()
                if hub != startedHubNote, hub != response.note, !chainSent.contains(hub) {
                    publish(hub, .clean)
                } else {
                    publish(response.note, .saved)
                }
            } else {
                // Typed on during the save: the newer text stays unsaved,
                // unless it went back to the hub's note.
                let caughtUp = text == savedNote()
                if caughtUp { clearDraft() }
                publish(text, caughtUp ? .clean : .editing)
            }
            // An unchanged note projects "removed" and wakes no one.
            return SaveOutcome(saved: true, woke: !wasWorking && response.receipt.projectionState == .pending)
        } catch {
            // A lost acknowledgment may have already woken the agent. Replay its exact request.
            unansweredRequest = error is WireCallError ? nil : request
            failedInstance = instanceId
            storeDraft(text)
            publish(text, text == sending ? .failed : .editing)
            return SaveOutcome(saved: false, woke: false)
        }
    }

    // MARK: Drafts

    private func scheduleDraft(_ value: String) {
        draftValue = value
        draftTimer?.cancel()
        draftTimer = Task { [weak self, clock] in
            do {
                try await clock.sleep(for: Self.draftWriteDebounce)
            } catch {
                return
            }
            guard let self, !Task.isCancelled else { return }
            self.draftTimer = nil
            self.writeDraft()
        }
    }

    private func writeDraft() {
        draftTimer?.cancel()
        draftTimer = nil
        guard let value = draftValue else { return }
        draftValue = nil
        // A value the hub already holds needs no draft.
        storeDraft(value == savedNote() ? nil : value)
    }

    private func clearDraft() {
        draftTimer?.cancel()
        draftTimer = nil
        draftValue = nil
        storeDraft(nil)
    }

    /// Reads the hub's whole drafts record fresh each time, so two sessions
    /// open under one hub keep each other's drafts.
    private func storeDraft(_ value: String?) {
        var drafts = (try? persistence.load([String: String].self, forKey: draftsKey)) ?? [:]
        drafts[ref] = value
        // A failed write leaves the text in memory for this launch.
        if drafts.isEmpty {
            try? persistence.remove(forKey: draftsKey)
        } else {
            try? persistence.save(drafts, forKey: draftsKey)
        }
    }

    private func cancelTimer() {
        timer?.cancel()
        timer = nil
    }

    private func publish(_ text: String, _ phase: Phase) {
        self.text = text
        self.phase = phase
    }
}
