import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// Edits stay with this Info page; the conversation draft belongs to the dock.
struct SessionInfoFields: View {
    let scope: SessionScope
    let hub: HubScope
    let row: NavigationSessionSummary?
    @Binding var pinID: String?

    @Environment(AppModel.self) private var app
    private enum Field: String { case name, goal, section, effort }
    @State private var editing: Field?
    @FocusState private var focus: Field?
    @State private var draft = ""
    @State private var newPin: PinSection?
    @State private var busy = false
    @State private var error: (field: Field, message: String)?

    private var trimmed: String { draft.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var name: String { scope.title.isEmpty ? row?.title ?? "" : scope.title }
    private var objective: String { scope.thread.model?.goal?.objective ?? "" }
    private var canRename: Bool { row?.rename == true && row?.offline == false }
    private var canSetGoal: Bool { scope.supports(.goal) }
    private var canBeginEdit: Bool { editing == nil }

    private var role: Text? {
        if let model = scope.thread.model {
            return StateWords.managerRole(manager: model.manager, projectManager: model.projectManager)
        }
        guard let row else { return nil }
        return StateWords.managerRole(manager: row.manager, projectManager: row.projectManager)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            if !name.isEmpty || canRename { nameControl; failure(.name) }
            if let role {
                SessionInfoValue(label: Text("Role"), value: role)
                    .accessibilityIdentifier("overview.info.role")
            }
            if canSetGoal || !objective.isEmpty { goalControl; failure(.goal) }
            if let model = scope.thread.model { agentControls(model) }
            failure(.effort)
            if row?.kind == "session" { pinControl; failure(.section) }
        }
        .disabled(busy)
        .padding(.horizontal, Metrics.pageMargin)
        .padding(.vertical, 8)
        .overviewRow(textInset: Metrics.pageMargin)
    }

    private var nameControl: some View {
        VStack(alignment: .leading, spacing: 4) {
            caption("Name")
            if editing == .name {
                TextField("Name", text: $draft)
                    .textStyle(.heading1)
                    .frame(minHeight: Metrics.minimumTarget)
                    .focused($focus, equals: .name)
                    .submitLabel(.done)
                    .onSubmit(saveName)
                    .accessibilityIdentifier("overview.info.name.editor")
                editButtons(.name, submit: "Done", disabled: trimmed.isEmpty || trimmed == name || !canRename, save: saveName)
            } else if canRename {
                Button { edit(.name, value: name) } label: {
                    HStack {
                        nameText
                        Spacer(minLength: 8)
                        Image(systemName: "pencil").foregroundStyle(Theme.inkSecondary).accessibilityHidden(true)
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .disabled(!canBeginEdit)
                .accessibilityHint("Edit name")
                .accessibilityIdentifier("overview.info.name")
            } else {
                nameText.accessibilityIdentifier("overview.info.name")
            }
        }
    }

    /// The name shown whole: this is the page for reading it.
    private var nameText: some View {
        Text(verbatim: name).textStyle(.heading1).foregroundStyle(Theme.ink)
            .multilineTextAlignment(.leading)
            .fixedSize(horizontal: false, vertical: true)
            .frame(minHeight: Metrics.minimumTarget, alignment: .leading)
            .accessibilityAddTraits(.isHeader)
    }

    @ViewBuilder private var goalControl: some View {
        if editing == .goal {
            VStack(alignment: .leading, spacing: 4) {
                goalCaption
                TextField("What should this session accomplish?", text: $draft, axis: .vertical)
                    .lineLimit(3...8)
                    .textStyle(.prose)
                    .focused($focus, equals: .goal)
                    .accessibilityIdentifier("overview.info.goal.editor")
                if !trimmed.isEmpty {
                    Text("Setting a goal can start work.").textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
                }
                editButtons(.goal, submit: trimmed.isEmpty && !objective.isEmpty ? "Clear goal" : "Set goal",
                            disabled: trimmed == objective || !canSetGoal) {
                    perform(.goal) { try await scope.setGoal(trimmed); editing = nil }
                }
            }
        } else {
            Group {
                if objective.isEmpty { displayedGoal }
                else { displayedGoal.copiesOnLongPress(objective) }
            }
            .accessibilityIdentifier("overview.info.goal")
        }
    }

    @ViewBuilder private var displayedGoal: some View {
        if canSetGoal {
            Button { edit(.goal, value: objective) } label: {
                if objective.isEmpty {
                    SessionInfoValue(label: Text("Goal"), value: Text("Add a goal"), valueInk: Theme.accentInk)
                } else {
                    goalText
                }
            }
            .buttonStyle(.plain)
            .disabled(!canBeginEdit)
            .accessibilityHint(objective.isEmpty ? Text("Add a goal") : Text("Edit goal"))
        } else {
            goalText
        }
    }

    private var goalText: some View {
        VStack(alignment: .leading, spacing: 4) {
            goalCaption
            Text(verbatim: objective).textStyle(.prose).foregroundStyle(Theme.ink)
        }
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
        .contentShape(Rectangle())
        .accessibilityElement(children: .combine)
    }

    private var goalCaption: some View {
        HStack(alignment: .firstTextBaseline, spacing: Space.xs) {
            caption("Goal")
            switch scope.thread.model?.goal.map({ GoalStatus(rawValue: $0.status) }) {
            case .active: goalState("Active")
            case .complete: goalState("Met")
            case .blocked: goalState("Blocked")
            default: EmptyView()
            }
        }
    }

    /// The goal's state, set after the label with a dot that VoiceOver skips.
    @ViewBuilder private func goalState(_ words: LocalizedStringKey) -> some View {
        Text(verbatim: "·")
            .textStyle(.groupLabel)
            .foregroundStyle(Theme.inkSecondary)
            .accessibilityHidden(true)
        GroupLabel(words, isHeading: false)
    }

    @ViewBuilder private func agentControls(_ model: ThreadModel) -> some View {
        let showsModel = !model.model.isEmpty || scope.supports(.model)
        let showsEffort = model.supportsReasoning || model.reasoningEffort != nil || model.defaultReasoningEffort != nil
        if showsModel || showsEffort {
            group("Agent") {
                let value = Text(verbatim: model.catalogModelID)
                if scope.supports(.model) {
                    Button {
                        app.router.inspectorPath.append(.sessionCommand(ref: scope.ref, command: .model))
                    } label: {
                        SessionInfoValue(label: Text("Model"), value: value, symbol: "chevron.forward")
                    }
                    .buttonStyle(.plain)
                    .accessibilityIdentifier("overview.info.model")
                } else if showsModel {
                    SessionInfoValue(label: Text("Model"), value: value).accessibilityIdentifier("overview.info.model")
                }
                if showsEffort {
                    if showsModel { Hairline() }
                    effortControl(model)
                }
            }
        }
    }

    @ViewBuilder private func effortControl(_ model: ThreadModel) -> some View {
        let current = model.reasoningEffort ?? ""
        let value = effortLabel(current, model: model)
        if scope.supports(.effort) {
            Menu {
                ForEach([""] + model.reasoningEffortLevels.filter { !$0.isEmpty }, id: \.self) { level in
                    Button {
                        perform(.effort) { try await scope.setEffort(level) }
                    } label: {
                        let option = effortLabel(level, model: model)
                        if level == current { Label { option } icon: { Image(systemName: "checkmark") } }
                        else { option }
                    }
                    .accessibilityIdentifier(level.isEmpty ? "overview.info.effort.default" : "overview.info.effort.level.\(level)")
                }
            } label: {
                SessionInfoValue(label: Text("Reasoning effort"), value: value, symbol: "chevron.up.chevron.down")
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier("overview.info.effort")
        } else {
            SessionInfoValue(label: Text("Reasoning effort"), value: value).accessibilityIdentifier("overview.info.effort")
        }
    }

    private func effortLabel(_ level: String, model: ThreadModel) -> Text {
        if level.isEmpty, let reported = model.defaultReasoningEffort, !reported.isEmpty {
            return Text("Model default (\(reported.capitalized))")
        }
        return reasoningEffortLabel(level)
    }

    private var pinControl: some View {
        group("Board") {
            let section = hub.board.pinSections.first { $0.id == pinID }
            let name = section?.descriptor.name ?? (newPin?.id == pinID ? newPin?.name : nil)
            let value = name.map(Text.init(verbatim:)) ?? pinStatus
            Menu {
                ForEach(hub.board.pinSections) { item in
                    Button {
                        perform(.section) { updatePin(try await hub.organization.setPin(ref: scope.ref, section: item.id)) }
                    } label: {
                        if item.id == pinID { Label(item.descriptor.name, systemImage: "checkmark") }
                        else { Text(verbatim: item.descriptor.name) }
                    }
                }
                if let pinID, !pinID.isEmpty {
                    Button("Unpin", systemImage: "pin.slash") {
                        perform(.section) { try await hub.organization.unpin(scope.ref); updatePin(PinSection()) }
                    }
                    .accessibilityIdentifier("overview.info.pin.unpin")
                }
                Button("New section…", systemImage: "plus") { edit(.section, value: "") }
                    .disabled(!canBeginEdit)
                    .accessibilityIdentifier("overview.info.pin.new")
            } label: {
                SessionInfoValue(label: Text("Pinned section"), value: value, symbol: "chevron.up.chevron.down")
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier("overview.info.pin")
            if editing == .section {
                Hairline()
                VStack(alignment: .leading) {
                    TextField("New section name", text: $draft)
                        .focused($focus, equals: .section)
                        .accessibilityIdentifier("overview.info.section.editor")
                    editButtons(.section, submit: "Create & Pin", disabled: trimmed.isEmpty) {
                        perform(.section) { updatePin(try await hub.organization.setPin(ref: scope.ref, newSection: trimmed)); editing = nil }
                    }
                }
            }
        }
    }

    private var pinStatus: Text {
        guard let pinID else { return Text("Unknown") }
        return pinID.isEmpty ? Text("Not pinned") : Text("Pinned")
    }

    /// A labelled group of plain rows on the page, split by hairlines, as
    /// the workspace facts under them are.
    private func group<Content: View>(_ title: LocalizedStringKey, @ViewBuilder content: () -> Content) -> some View {
        VStack(alignment: .leading, spacing: Space.xs) {
            caption(title)
            VStack(spacing: 0, content: content)
        }
    }

    private func caption(_ title: LocalizedStringKey) -> some View {
        GroupLabel(title)
    }

    private func editButtons(_ field: Field, submit: LocalizedStringKey, disabled: Bool, save: @escaping () -> Void) -> some View {
        HStack {
            Button(role: .cancel) { editing = nil; error = nil } label: {
                Text("Cancel").frame(minHeight: Metrics.minimumTarget)
            }
            .buttonStyle(.borderless)
            .accessibilityIdentifier("overview.info.\(field.rawValue).cancel")
            Spacer(minLength: 4)
            Button(action: save) {
                Text(submit).frame(minHeight: Metrics.minimumTarget)
            }
            .buttonStyle(.borderless)
            .disabled(disabled)
            .accessibilityIdentifier("overview.info.\(field.rawValue).\(field == .name ? "done" : "submit")")
        }
    }

    private func edit(_ field: Field, value: String) {
        guard canBeginEdit else { return }
        draft = value
        error = nil
        editing = field
        focus = field
    }

    private func saveName() {
        guard canRename, !trimmed.isEmpty, trimmed != name else { return }
        perform(.name) { try await scope.rename(trimmed); editing = nil }
    }

    private func updatePin(_ pin: PinSection) {
        newPin = pin
        pinID = pin.id
    }

    @ViewBuilder private func failure(_ field: Field) -> some View {
        if let error, error.field == field {
            Text(verbatim: error.message).textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
                .accessibilityIdentifier("overview.info.editError")
        }
    }

    private func perform(_ field: Field, _ action: @escaping @MainActor () async throws -> Void) {
        guard !busy else { return }
        busy = true
        error = nil
        Task {
            defer { busy = false }
            do { try await action() }
            catch { self.error = (field, error.localizedDescription) }
        }
    }
}

/// A setting as a plain row: its label in secondary ink, its value in ink,
/// and the mark of what a tap does. Use the full row for a long value or
/// large Dynamic Type instead of truncating it.
struct SessionInfoValue: View {
    let label: Text
    let value: Text
    var valueInk = Theme.ink
    /// The mark at the trailing edge: `chevron.forward` for a row that goes
    /// to a page, `chevron.up.chevron.down` for one that picks a value in
    /// place. A forward chevron right after a row's words instead, as on
    /// Session actions, means it opens here.
    var symbol: String? = nil

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: Space.xs) {
            ViewThatFits(in: .horizontal) {
                HStack(alignment: .firstTextBaseline, spacing: Space.s) {
                    label.foregroundStyle(Theme.inkSecondary).fixedSize()
                    Spacer(minLength: 0)
                    value.foregroundStyle(valueInk).fixedSize()
                }
                VStack(alignment: .leading, spacing: Space.xs) {
                    label.foregroundStyle(Theme.inkSecondary)
                    value.foregroundStyle(valueInk)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            if let symbol {
                Image(systemName: symbol).textStyle(.mark).foregroundStyle(Theme.inkTertiary).accessibilityHidden(true)
            }
        }
        .textStyle(.supporting)
        .frame(minHeight: Metrics.minimumTarget)
        .contentShape(Rectangle())
        .accessibilityElement(children: .combine)
    }
}
