import EvenerCore
import EvenerDesign
import HubPairing
import SwiftUI

/// The saved hubs, for the Settings sheet: which one is in use, switching,
/// renaming, removing, and adding another.
///
/// It is a list with a title, made to be pushed inside the Settings sheet's
/// navigation stack.
public struct HubsList: View {
    private let hubs: HubsStore
    private let flow: PairingFlow
    /// The blocked hub that may be paired again over HTTPS in place.
    private let repairID: UUID?

    @State private var renaming: SavedHub?
    @State private var newName = ""
    private struct Removal {
        let hub: SavedHub
        let work: HubRemovalWork
    }

    @State private var removing: Removal?
    @State private var refusal: HubCredentialStoreError?
    @State private var queueIssue: HubRemovalError?
    @State private var isAdding = false

    /// - Parameters:
    ///   - hubs: The saved hubs.
    ///   - flow: The pairing flow that "Add a hub" shows and drives. It may
    ///     be the one the first screen uses; only one of the two is ever on
    ///     screen.
    ///   - repairID: The blocked hub a swipe offers to pair again over HTTPS.
    public init(hubs: HubsStore, flow: PairingFlow, repairID: UUID? = nil) {
        self.hubs = hubs
        self.flow = flow
        self.repairID = repairID
    }

    public var body: some View {
        PaperList {
            Section {
                ForEach(hubs.hubs) { hub in
                    HubRow(name: hub.name, address: hub.origin.serialized, isActive: hub.id == hubs.activeHub?.id) {
                        hubs.activate(hub.id)
                    }
                    .accessibilityIdentifier("hubs.pairing." + hub.id.uuidString)
                    .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                        Button {
                            beginRemoving(hub)
                        } label: {
                            Label {
                                Text("Remove", comment: "Swipe action that removes a saved hub.")
                            } icon: {
                                Image(systemName: "trash")
                            }
                        }
                        .tint(Theme.destructiveAction)
                        Button {
                            beginRenaming(hub)
                        } label: {
                            Label {
                                Text("Rename", comment: "Swipe action that renames a saved hub.")
                            } icon: {
                                Image(systemName: "pencil")
                            }
                        }
                        .tint(Theme.secondaryAction)
                        if hub.id == repairID {
                            Button {
                                flow.repair(hub)
                                isAdding = true
                            } label: {
                                Label {
                                    Text("Pair again", comment: "Swipe action that pairs a blocked hub over HTTPS.")
                                } icon: {
                                    Image(systemName: "arrow.triangle.2.circlepath")
                                }
                            }
                            .tint(Theme.secondaryAction)
                        }
                    }
                    .contextMenu {
                        Button {
                            beginRenaming(hub)
                        } label: {
                            Label {
                                Text("Rename", comment: "Menu item that renames a saved hub.")
                            } icon: {
                                Image(systemName: "pencil")
                            }
                        }
                        Button {
                            beginRemoving(hub)
                        } label: {
                            Label {
                                Text("Remove", comment: "Menu item that removes a saved hub.")
                            } icon: {
                                Image(systemName: "trash")
                            }
                        }
                    }
                }
            } footer: {
                if hubs.hubs.count > 1 {
                    Text("Evener shows the sessions of the hub with the checkmark.",
                         comment: "Footer of the list of saved hubs when there is more than one.")
                }
            }
            Section {
                Button {
                    isAdding = true
                } label: {
                    Label {
                        Text("Add a hub", comment: "Button that pairs another hub.")
                    } icon: {
                        Image(systemName: "plus")
                    }
                }
                .accessibilityIdentifier("hubs.add")
            }
        }
        .navigationTitle(Text("Hubs", comment: "Title of the list of saved hubs."))
        .toolbarTitleDisplayMode(.inline)
        .alert(Text("Rename hub", comment: "Title of the alert that renames a saved hub."), item: $renaming) { hub in
            TextField(text: $newName) {
                Text("Name", comment: "Label of the field for a hub's name.")
            }
            Button {
                rename(hub)
            } label: {
                Text("Save", comment: "Button that saves a hub's new name.")
            }
            Button(role: .cancel) {} label: {
                Text("Cancel", comment: "Button that leaves a hub's name as it was.")
            }
        }
        .alert(
            LocalizedStringResource("Remove this hub?", comment: "Title of the confirmation for removing a saved hub."),
            item: $removing
        ) { removal in
            if removal.work.count > 0 {
                Button(role: .destructive) { remove(removal) } label: {
                    Text("Discard local work and remove hub")
                }
            } else {
                Button(role: .destructive) { remove(removal) } label: {
                    Text("Remove \(removal.hub.name)", comment: "Button that confirms removing a saved hub. The placeholder is the hub's name.")
                }
            }
            Button(role: .cancel) { } label: { Text("Keep hub") }
        } message: { removal in
            if removal.work.count > 0 {
                if removal.work.deliveryUncertain {
                    Text("Removing \(removal.hub.name) discards local submissions and their attachments. Some may already have reached the hub. You’ll also lose access to drafts and their attachments on this iPhone.")
                } else {
                    Text("Removing \(removal.hub.name) discards local submissions and their attachments. You’ll also lose access to drafts and their attachments on this iPhone, even if you pair again.")
                }
            } else {
                Text("This iPhone forgets \(removal.hub.name). You’ll lose access to its conversation drafts, new session drafts and their attachments, even if you pair again. Sessions on the hub stay available.")
            }
        }
        .alert(
            String(localized: "The Keychain refused", comment: "Title of the alert shown when a hub could not be renamed or removed."),
            item: $refusal
        ) { _ in
            Button(role: .cancel) {} label: {
                Text("OK", comment: "Button that dismisses an alert.")
            }
        } message: { refusal in
            refusalMessage(refusal)
        }
        .alert(String(localized: "Hub kept"), item: $queueIssue) { _ in
            Button("OK", role: .cancel) {}
        } message: { issue in
            if case .couldNotDiscard = issue {
                Text("This iPhone couldn’t discard the saved submissions. Try again to remove this hub.")
            } else {
                Text("This iPhone couldn’t read the hub’s saved submissions. Try again when they are available.")
            }
        }
        .sheet(isPresented: $isAdding, onDismiss: flow.cancel) {
            PairingSheet(flow: flow) { isAdding = false }
        }
        #if DEBUG
        .task(id: hubs.activeHub != nil) {
            guard let opening = debugOpening else { return }
            switch (opening, hubs.activeHub) {
            case (.adding, _): isAdding = true
            case (.renaming, let hub?): beginRenaming(hub)
            case (.removing, let hub?): beginRemoving(hub)
            case (.renaming, nil), (.removing, nil): break
            }
        }
        #endif
        .evenerTheme()
    }

    #if DEBUG
    /// A sheet, alert or dialog for a debug route to open the list on, since
    /// a screenshot cannot tap.
    enum DebugOpening {
        case adding, renaming, removing
    }

    var debugOpening: DebugOpening?
    #endif

    private func beginRenaming(_ hub: SavedHub) {
        newName = hub.name
        renaming = hub
    }

    private func rename(_ hub: SavedHub) {
        let name = newName
        Task {
            do throws(HubCredentialStoreError) {
                try await hubs.rename(hub.id, to: name)
            } catch .invalidName {
                // An empty name changes nothing; the hub keeps the one it had.
            } catch {
                refusal = error
            }
        }
    }

    private func beginRemoving(_ hub: SavedHub) {
        do {
            removing = Removal(hub: hub, work: try hubs.removalWork(for: hub.id))
        } catch {
            queueIssue = .unreadableQueue(error)
        }
    }

    private func remove(_ removal: Removal) {
        Task {
            do throws(HubRemovalError) {
                try await hubs.remove(removal.hub.id, discarding: removal.work)
            } catch .needsConfirmation(let work) {
                removing = Removal(hub: removal.hub, work: work)
            } catch .credential(let error) {
                refusal = error
            } catch {
                queueIssue = error
            }
        }
    }
}

/// One saved hub: its name, its address in SF Mono, and a checkmark when it
/// is the one in use. Tapping it switches to it.
private struct HubRow: View {
    let name: String
    let address: String
    let isActive: Bool
    let activate: () -> Void

    var body: some View {
        Button(action: activate) {
            HStack(alignment: .center, spacing: 12) {
                VStack(alignment: .leading, spacing: 3) {
                    Text(name)
                        .textStyle(.rowTitle)
                        .foregroundStyle(Theme.ink)
                    Text(address)
                        .textStyle(.code)
                        .foregroundStyle(Theme.inkSecondary)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                if isActive {
                    Image(systemName: "checkmark")
                        .font(.system(.body, design: .default, weight: .semibold))
                        .foregroundStyle(Theme.accentInk)
                        .accessibilityHidden(true)
                }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityElement(children: .combine)
        .accessibilityAddTraits(isActive ? .isSelected : [])
        .accessibilityHint(isActive
            ? Text("In use", comment: "Accessibility hint of the hub the app is using.")
            : Text("Switches to this hub", comment: "Accessibility hint of a saved hub that is not in use."))
    }
}

/// The pairing screen as a sheet: over the hubs list, and wherever else the
/// app offers to pair with another hub. It closes itself once a hub is
/// paired.
struct PairingSheet: View {
    let flow: PairingFlow
    let close: () -> Void

    var body: some View {
        NavigationStack {
            PairingView(flow: flow)
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) {
                        Button(role: .cancel, action: close) {
                            Label {
                                Text("Cancel", comment: "Button that closes the sheet for adding a hub.")
                            } icon: {
                                Image(systemName: "xmark")
                            }
                        }
                        .accessibilityIdentifier("pairing.sheet.cancel")
                    }
                }
        }
        .onChange(of: isPaired) {
            if isPaired { close() }
        }
    }

    private var isPaired: Bool {
        if case .paired = flow.step { true } else { false }
    }
}

/// Why a hub could not be renamed or removed.
private func refusalMessage(_ refusal: HubCredentialStoreError) -> Text {
    switch refusal {
    case .keychain(let status):
        Text("This iPhone's Keychain would not make the change (status \(status, format: .number.grouping(.never))). Try again.",
             comment: "The placeholder is a numeric system status code.")
    case .notFound:
        Text("That hub is no longer saved.", comment: "Shown when a hub to rename or remove is already gone.")
    case .invalidName:
        Text("A hub needs a name.", comment: "Shown when a hub's new name is empty.")
    }
}
