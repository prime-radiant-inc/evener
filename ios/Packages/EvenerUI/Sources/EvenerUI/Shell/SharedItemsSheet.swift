import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

@MainActor @Observable
final class SharedItems {
    let inbox: ShareInbox?
    private(set) var pending: [IncomingShare] = []
    var problem: String?
    private var offered = Set<UUID>()

    init(group: URL? = (Bundle.main.object(forInfoDictionaryKey: "EvenerShareGroup") as? String)
        .flatMap { FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: $0) }) {
        inbox = group.map { ShareInbox(directory: $0.appending(path: "Shared Items", directoryHint: .isDirectory)) }
    }

    func refresh() {
        do {
            pending = try inbox?.pending() ?? []
            problem = nil
        } catch {
            pending = []
            problem = "This iPhone couldn’t read the saved items."
        }
    }

    func offer(in app: AppModel) {
        refresh()
        offerPending(in: app)
    }

    func offerPending(in app: AppModel) {
        guard app.hub != nil, !app.isExploringDemo,
              app.router.sheet == nil || app.router.sheet == .sharedItems else { return }
        let available = Set(pending.map(\.id))
        let hasNewItems = !available.isSubset(of: offered)
        offered = available
        if hasNewItems, app.router.sheet == nil { app.router.present(.sharedItems) }
    }

    func place(_ share: IncomingShare, ref: String?, on hub: HubScope, in app: AppModel) async throws {
        guard let inbox else { throw CocoaError(.fileNoSuchFile) }
        let attachments = try await Self.attachments(for: share, in: inbox)
        guard app.hub === hub, app.router.sheet == .sharedItems else { return }
        let destination = ShareDestination(hub: hub.hub.id, ref: ref)
        if let previous = try inbox.destination(for: share.id), previous != destination { throw ComposerSubmitError.unavailable }
        try inbox.bind(destination, to: share.id)
        do { try hub.acceptShare(id: share.id, text: share.text, attachments: attachments, ref: ref, pending: Set(pending.map(\.id))) }
        catch ShareDeliveryError.verificationPending { throw ShareDeliveryError.verificationPending }
        catch {
            try inbox.unbind(share.id)
            throw error
        }
        try inbox.finish(share.id)
        refresh()
        if let ref {
            app.router.dismissSheet()
            app.router.open(ref)
            app.router.path = []
        } else {
            app.router.present(.newSession)
        }
    }

    @concurrent static func attachments(for share: IncomingShare, in inbox: ShareInbox) async throws -> [ComposerAttachment] {
        try (share.files ?? []).map { file in
            let bytes = try inbox.bytes(of: file, in: share)
            // The share extension also accepts Apple camera photos as bounded raster sources.
            let mediaType = file.mediaType.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            let cameraPhoto = mediaType == "image/heic" || mediaType == "image/heif"
            if cameraPhoto || AttachmentLimits.classify(mediaType: mediaType, byteCount: bytes.count) == .image,
               let image = try? ImagePreparer.image(data: bytes, mediaType: mediaType, name: file.name) {
                return ComposerAttachment(marker: 0, kind: .image, mediaType: image.mediaType, data: image.data, name: image.name)
            }
            return ComposerAttachment(marker: 0, kind: .file, mediaType: file.mediaType, data: bytes, name: file.name)
        }
    }
}

struct SharedItemsSheet: View {
    @Environment(AppModel.self) private var app
    @Environment(SharedItems.self) private var shares
    @State private var selected: UUID?

    var body: some View {
        NavigationStack {
            Group {
                if let hub = app.hub, !hub.isDemo,
                   let share = shares.pending.first(where: { $0.id == selected }) ?? shares.pending.first {
                    ShareDestinationView(share: share, hub: hub, selected: $selected)
                        .id([share.id, hub.hub.id])
                } else if let problem = shares.problem {
                    ContentUnavailableView { Label("Shared items", systemImage: "tray") } description: {
                        Text(verbatim: problem)
                    } actions: { Button("Try again") { shares.refresh() } }
                } else {
                    ContentUnavailableView("Shared items", systemImage: "tray",
                                           description: Text("Open a paired hub to add a shared item to a draft."))
                }
            }
            .navigationTitle("Add to a draft")
            .toolbarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button { app.router.dismissSheet() } label: { Label("Later", systemImage: "xmark") }
                }
            }
        }
    }
}

private struct ShareDestinationView: View {
    let share: IncomingShare
    let hub: HubScope
    @Binding var selected: UUID?
    @Environment(AppModel.self) private var app
    @Environment(SharedItems.self) private var shares
    @State private var query = ""
    @State private var results: [SearchResult] = []
    @State private var busy = false
    @State private var problem: String?
    @State private var bound: ShareDestination?

    var body: some View {
        PaperForm {
            Section {
                if shares.pending.count > 1 {
                    Picker("Shared item", selection: Binding(get: { share.id }, set: { selected = $0 })) {
                        ForEach(shares.pending) { item in Text(verbatim: title(item)).tag(item.id) }
                    }
                }
                if !share.text.isEmpty { Text(verbatim: share.text).lineLimit(3) }
                ForEach(share.files ?? [], id: \.relPath) { file in Label(file.name, systemImage: "paperclip") }
            }
            if app.hubs.hubs.count > 1 {
                Section {
                    Picker("Hub", selection: Binding(get: { hub.hub.id }, set: { app.chooseShareHub($0) })) {
                        ForEach(app.hubs.hubs) { saved in
                            // A menu picker shows one line per choice.
                            Text(verbatim: app.hubs.addressToTellApart(saved).map { "\(saved.name) · \($0)" } ?? saved.name)
                                .tag(saved.id)
                        }
                    }
                }
            }
            Section {
                if let bound {
                    if bound.hub == hub.hub.id {
                        Button { place(ref: bound.ref) } label: { Label("Finish adding to the selected draft", systemImage: "tray.and.arrow.down") }
                    } else if bound.hubWasForgotten(in: app.hubs) {
                        Text("The original hub was removed. Its draft may already contain this share.")
                        Button("Choose another destination") {
                            guard let inbox = shares.inbox else { return }
                            do {
                                self.bound = try inbox.releaseForgottenDestination(bound, for: share.id, in: app.hubs)
                                problem = nil
                            } catch { problem = error.localizedDescription }
                        }
                        .accessibilityIdentifier("share.chooseAnotherDestination")
                    } else {
                        Text("Choose the hub you selected to finish saving this share.")
                    }
                } else {
                    Button { place(ref: nil) } label: { Label("New session", systemImage: "square.and.pencil") }
                        .accessibilityIdentifier("share.newSession")
                    TextField("Find a conversation", text: $query)
                        .textInputAutocapitalization(.never).autocorrectionDisabled().accessibilityIdentifier("share.search")
                    ForEach(destinations, id: \.ref) { row in
                        Button { place(ref: row.ref) } label: {
                            VStack(alignment: .leading, spacing: 3) {
                                Text(verbatim: row.title)
                                if !row.project.isEmpty { Text(verbatim: row.project).font(.caption).foregroundStyle(Theme.inkSecondary) }
                            }
                        }.accessibilityIdentifier("share.session." + row.ref)
                    }
                }
                if busy { ProgressView() }
                if let problem { Text(verbatim: problem).foregroundStyle(Theme.inkSecondary) }
            } header: { Text("Destination") }
        }
        .disabled(busy)
        .task(id: share.id) {
            do {
                bound = try shares.inbox?.destination(for: share.id)
                if let bound, bound.hub == hub.hub.id { place(ref: bound.ref) }
            } catch { problem = error.localizedDescription }
        }
        .task(id: query) {
            results = []
            guard !query.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return }
            do {
                try await Task.sleep(for: .milliseconds(200))
                let answer = try await hub.session.call(.evenerSearch, SearchParams(query: query))
                try Task.checkCancellation()
                guard app.hub === hub else { return }
                results = answer.live + answer.past
            } catch { if !Task.isCancelled { problem = "Couldn’t search the hub. Try a recent conversation or a new draft." } }
        }
    }

    private struct Destination {
        let ref: String
        let title: String
        let project: String
    }

    private var destinations: [Destination] {
        var seen = Set<String>()
        let recent = hub.recentConversations.map { Destination(ref: $0.ref, title: $0.title, project: "") }
        let board = hub.board.live.rows.map { Destination(ref: $0.ref, title: $0.title, project: $0.project) }
        let choices = query.isEmpty ? board + recent : results.map { Destination(ref: $0.ref, title: $0.title, project: $0.project) }
        return choices.filter { !$0.ref.isEmpty && seen.insert($0.ref).inserted }
    }

    private func title(_ share: IncomingShare) -> String {
        share.text.isEmpty ? share.files?.first?.name ?? "Shared item" : String(share.text.prefix(60))
    }

    private func place(ref: String?) {
        guard !busy, let inbox = shares.inbox else { return }
        busy = true
        problem = nil
        Task {
            defer { busy = false }
            do {
                try await shares.place(share, ref: ref, on: hub, in: app)
            } catch {
                bound = try? inbox.destination(for: share.id)
                problem = "The share is still saved. Check the draft’s attachment limits or choose another destination."
            }
        }
    }
}
