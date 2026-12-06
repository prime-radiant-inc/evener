import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct TranscriptDisplaySettings: View {
    let settings: AppSettings
    let store: TranscriptDisplayStore?
    let deviceOnly: Bool
    @State private var scope: Scope = .device
    @State private var reviewingConflict = false
    @State private var replacingUnreadable = false

    private enum Scope { case device, mobile, desktop }
    private var layout: TranscriptViewportClass { scope == .desktop ? .desktop : .mobile }
    private var device: TranscriptDisplayConfig { store?.effective ?? settings.transcriptOverride ?? .intent }
    private var config: TranscriptDisplayConfig {
        guard scope != .device, let store else { return device }
        return store.draft(layout) ?? store.confirmed(layout).config
    }
    private var saving: Bool { scope != .device && store?.saving.contains(layout) == true }

    var body: some View {
        PaperForm {
            if !deviceOnly, store != nil {
                Picker("Applies to", selection: $scope) {
                    Text("This iPhone").tag(Scope.device).accessibilityIdentifier("verbosity.device")
                    Text("Mobile").tag(Scope.mobile).accessibilityIdentifier("verbosity.mobile")
                    Text("Desktop").tag(Scope.desktop).accessibilityIdentifier("verbosity.desktop")
                }
                .pickerStyle(.segmented)
                .accessibilityIdentifier("verbosity.scope")
            }
            if scope == .device {
                Section {
                    Button { if let store { store.setLocal(nil) } else { settings.transcriptOverride = nil } } label: {
                        HStack {
                            Text("Use mobile default")
                            Spacer()
                            if (store != nil ? store?.local : settings.transcriptOverride) == nil {
                                Image(systemName: "checkmark").accessibilityHidden(true)
                            }
                        }
                    }
                    .accessibilityIdentifier("verbosity.follow")
                } footer: { Text("Changes here apply immediately to conversations on this iPhone.") }
            } else if let store {
                Section {
                    if store.unsupported {
                        Text("This hub does not support synced transcript settings. You can still change this iPhone’s view.")
                    } else if store.conflicted(layout) {
                        LabeledContent { Text(store.confirmed(layout).config.displayName) } label: { Text("Current hub default") }
                        Text("Another device changed this default. Your edits are saved on this iPhone.")
                        Button("Use current hub default") { store.discard(layout) }
                    } else if store.failed.contains(layout) {
                        Text("The hub has not confirmed this change. Your edits are saved here.")
                    } else if store.waitingToSave(layout) {
                        Text("Your edits will sync when this iPhone reconnects.")
                    } else if store.readFailed {
                        Text("Waiting to read the hub’s transcript settings.")
                    } else {
                        Text(scope == .desktop ? "Default for desktop clients paired with this hub." : "Default for mobile clients paired with this hub.")
                    }
                    if store.draft(layout) != nil, !store.conflicted(layout) {
                        Button("Discard edits") { store.discard(layout) }.disabled(saving)
                    }
                }
            }
            if let store, store.storageFailed {
                Section {
                    Text("This iPhone could not save the transcript settings.")
                    if store.unreadable {
                        if deviceOnly {
                            Text("Open Transcript verbosity in Settings to recover your saved preferences.")
                        } else {
                            Button("Replace unreadable settings", role: .destructive) { replacingUnreadable = true }
                        }
                    }
                }
            }
            Section("Transcript detail") {
                ForEach(TranscriptVerbosity.allCases, id: \.self) { preset in
                    selection(preset.displayName, id: preset.rawValue, selected: config.content == preset.content) {
                        update { $0.content = preset.content }
                    }
                }
                selection("Custom", id: "custom", selected: config.content.kind == .custom) {
                    update { $0.content = TranscriptDisplayContent(kind: .custom, custom: $0.vector) }
                }
            }
            .disabled(saving || scope != .device && store?.unsupported == true)
            if config.content.kind == .custom {
                Section("Content") {
                    custom("Tool intent", \.toolIntent)
                    custom("Tool calls", \.toolCalls)
                    custom("Reasoning", \.reasoning)
                    custom("Expand tool details", \.expandByDefault)
                    custom("Open thinking", \.thinkingOpenByDefault)
                }.disabled(saving || scope != .device && store?.unsupported == true)
            }
            Section {
                DisclosureGroup("Diagnostics") {
                    advanced("Round timings", \.roundTimings)
                    advanced("Token counts", \.tokenCounts)
                    advanced("Estimated cost", \.estimatedCost)
                    advanced("System events", \.systemEvents)
                    advanced("Prompt events", \.promptEvents)
                    Picker("Hook exits", selection: Binding(get: { config.advanced.hookExits }, set: { next in
                        update { $0.advanced.hookExits = next }
                    })) {
                        Text("Failures").tag(TranscriptHookExitDetail.noneValue)
                        Text("Successful and failed").tag(TranscriptHookExitDetail.successful)
                        Text("All").tag(TranscriptHookExitDetail.all)
                    }
                }
            }.disabled(saving || scope != .device && store?.unsupported == true)
        }
        .navigationTitle(deviceOnly ? Text("Transcript on This iPhone") : Text("Transcript verbosity"))
        .toolbar {
            if scope != .device, let store, store.draft(layout) != nil {
                ToolbarItem(placement: .primaryAction) {
                    Button {
                        if store.conflicted(layout) { reviewingConflict = true } else { store.save(layout) }
                    } label: { Label("Save", systemImage: "checkmark") }
                    .disabled(saving || store.unsupported || store.waitingToSave(layout))
                    .accessibilityIdentifier("verbosity.save")
                }
            }
        }
        .confirmationDialog("Replace the current hub default with your edits?", isPresented: $reviewingConflict) {
            Button("Apply my edits") { store?.save(layout, replacingConflict: true) }
            Button("Cancel", role: .cancel) {}
        }
        .confirmationDialog("Replace unreadable transcript settings on this iPhone?", isPresented: $replacingUnreadable) {
            Button("Replace saved settings", role: .destructive) { store?.replaceUnreadableSettings() }
        } message: { Text("Any unsynced edits in the unreadable copy will be lost.") }
    }

    private func update(_ change: (inout TranscriptDisplayConfig) -> Void) {
        var next = config
        change(&next)
        if scope != .device { store?.edit(layout, next) }
        else if let store { store.setLocal(next) }
        else { settings.transcriptOverride = next }
    }
    private func selection(_ name: LocalizedStringKey, id: String, selected: Bool, choose: @escaping () -> Void) -> some View {
        Button(action: choose) {
            HStack {
                Text(name).foregroundStyle(Theme.ink)
                Spacer()
                if selected { Image(systemName: "checkmark").accessibilityHidden(true) }
            }.frame(minHeight: Metrics.minimumTarget)
        }
        .accessibilityAddTraits(selected ? .isSelected : [])
        .accessibilityIdentifier("settings.verbosity.\(id)")
    }
    private func custom(_ label: LocalizedStringKey, _ path: WritableKeyPath<TranscriptDisplayCustomContent, Bool>) -> some View {
        Toggle(label, isOn: Binding(get: { config.vector[keyPath: path] }, set: { next in
            update { $0.content.custom?[keyPath: path] = next }
        }))
    }
    private func advanced(_ label: LocalizedStringKey, _ path: WritableKeyPath<TranscriptDisplayAdvanced, Bool>) -> some View {
        Toggle(label, isOn: Binding(get: { config.advanced[keyPath: path] }, set: { next in
            update { $0.advanced[keyPath: path] = next }
        }))
    }
}

extension TranscriptDisplayConfig {
    var displayName: LocalizedStringKey {
        guard content.kind == .preset else { return "Custom" }
        return switch content.level {
        case .chat: "Chat"
        case .intent: "Intent"
        case .tools: "Tools"
        case .activity: "Activity"
        case .full: "Full"
        default: "Custom"
        }
    }
}
