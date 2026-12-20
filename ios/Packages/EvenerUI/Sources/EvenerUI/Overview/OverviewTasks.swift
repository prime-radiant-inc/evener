import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// Current and remaining work, with the finished steps available on demand.
struct OverviewTasks: View {
    let scope: SessionScope
    let tasks: [WireTask]
    let taskID: Int?
    @State private var finishedExpanded: Bool

    init(scope: SessionScope, tasks: [WireTask], taskID: Int?) {
        self.scope = scope
        self.tasks = tasks
        self.taskID = taskID
        _finishedExpanded = State(initialValue: taskID != nil)
    }

    var body: some View {
        let finished = tasks.filter(\.isFinished)
        Section {
            taskRows(tasks.filter { $0.status == .inProgress })
            taskRows(tasks.filter { $0.status != .inProgress && !$0.isFinished })
            if !finished.isEmpty {
                OverviewDisclosure(
                    isExpanded: $finishedExpanded, label: Text("^[\(finished.count) finished task](inflect: true)"))
                .accessibilityIdentifier("overview.tasks.finished")
                if finishedExpanded { taskRows(finished) }
            }
        }
        .overviewSection()
    }

    private func taskRows(_ tasks: [WireTask]) -> some View {
        ForEach(tasks, id: \.id) { task in
            NavigationLink(value: InspectorPage.task(ref: scope.ref, id: task.id)) {
                TaskRow(task: task, goes: true)
            }
            .navigationLinkIndicatorVisibility(.hidden)
            .id(task.id)
            .accessibilityIdentifier(task.id == taskID ? "overview.task.linked.\(task.id)" : "overview.task")
            .overviewRow()
        }
    }
}

private struct TaskRow: View {
    let task: WireTask
    /// Whether the row opens the task's details.
    var goes = false
    private let column = MarkColumn()

    var body: some View {
        MarkedRow {
            Image(systemName: symbol)
                .font(column.glyphFont)
                .foregroundStyle(task.isFinished ? Theme.inkTertiary : Theme.ink)
                .accessibilityHidden(true)
        } content: {
            OverviewRowLines(end: goes ? .push : .none) {
                // Semibold only while it is in progress. A finished task's
                // title stays in ink, as a finished job's does; its mark and,
                // for a cancelled one, the strikethrough say it is done.
                Text(verbatim: task.description)
                    .textStyle(.rowTitle)
                    .fontWeight(task.status == .inProgress ? .semibold : .regular)
                    .foregroundStyle(Theme.ink)
                    .strikethrough(task.status == .cancelled, color: Theme.inkTertiary)
                    .lineLimit(6)
            }
        }
        .inspectorRowPadding()
        .accessibilityElement(children: .combine)
        .accessibilityValue(state)
    }

    private var symbol: String {
        switch task.status {
        case .done: "checkmark.circle.fill"
        case .inProgress: "circle.lefthalf.filled"
        case .cancelled: "xmark.circle"
        default: "circle"
        }
    }

    private var state: Text {
        switch task.status {
        case .done: Text("Done", comment: "VoiceOver: a task in the plan is done.")
        case .inProgress: Text("In progress", comment: "VoiceOver: a task in the plan is underway.")
        case .cancelled: Text("Cancelled", comment: "VoiceOver: a task in the plan was cancelled.")
        default: Text("Not started", comment: "VoiceOver: a task in the plan has not started.")
        }
    }
}

private extension WireTask {
    var isFinished: Bool {
        status == .done || status == .cancelled
    }
}

struct TaskDetail: View {
    let scope: SessionScope
    let id: Int

    var body: some View {
        let store = scope.tasks
        let tasks = store?.tasks
        let task = tasks?.first { $0.id == id }
        PaperList(.flat) {
            if store?.failure != nil || store?.unsupported == true || (store == nil && scope.thread.readFailure != nil) {
                Text("Tasks unavailable").foregroundStyle(Theme.inkSecondary)
                    .accessibilityIdentifier("overview.task.unavailable")
            } else if tasks == nil {
                ProgressView("Loading…")
            } else if task == nil {
                Text("Task no longer listed").foregroundStyle(Theme.inkSecondary)
                    .accessibilityIdentifier("overview.task.removed")
            }
            if let task, let tasks {
                details(task, tasks: tasks)
            }
        }
        .navigationTitle(Text("Task #\(id)"))
        .toolbarTitleDisplayMode(.inline)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("overview.task.detail")
        .modifier(InspectorDemand(scope: scope, section: .tasks))
    }

    @ViewBuilder private func details(_ task: WireTask, tasks: [WireTask]) -> some View {
        Section {
            Text(verbatim: task.description).textStyle(.sectionTitle)
            if !task.type.rawValue.isEmpty { LabeledContent("Type", value: task.type.rawValue.capitalized) }
            if !task.reasoningEffort.isEmpty { LabeledContent("Effort", value: task.reasoningEffort) }
            TaskDate(label: "Created", timestamp: task.createdAt)
            TaskDate(label: "Updated", timestamp: task.updatedAt)
            TaskDate(label: "Completed", timestamp: task.completedAt)
        }
        if !task.dependsOn.isEmpty {
            Section("Depends on") {
                ForEach(task.dependsOn, id: \.self) { id in
                    if let dependency = tasks.first(where: { $0.id == id }) {
                        TaskRow(task: dependency)
                    } else {
                        Text("#\(id)")
                    }
                }
            }
        }
        if !task.prompt.isEmpty {
            Section("Prompt") { Text(verbatim: task.prompt).textSelection(.enabled) }
        }
        if !task.notes.isEmpty {
            Section("Progress notes") {
                ForEach(Array(task.notes.enumerated()), id: \.offset) { _, note in
                    Text(verbatim: note).textSelection(.enabled)
                }
            }
        }
    }
}

private struct TaskDate: View {
    let label: LocalizedStringKey
    let timestamp: String?

    var body: some View {
        if let timestamp, let date = hubDate(timestamp) {
            LabeledContent(label) { Text(date, format: .dateTime.year().month().day().hour().minute()) }
        }
    }
}
