import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The first part of an expanded call. Its row opens the complete evidence.
struct InlineToolPreview: View {
    let activity: Activity
    let scope: SessionScope

    var body: some View {
        let details = InlineToolDetails(activity.item, summary: activity.summary,
                                        intent: activity.intent, completed: activity.state == .completed, scope: scope)
        let needsResultLabel = details.arguments != nil || details.submittedSource != nil
        if let input = details.arguments {
            ToolPreviewSection(title: Text("Arguments"), identifier: "transcript.toolInput") {
                ToolValueContent(value: input, compact: true)
            }
        }
        if let source = details.submittedSource {
            ToolPreviewSection(title: Text("Submitted source"), identifier: "transcript.writeSource") {
                if source.isEmpty {
                    Text("Empty file").textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
                } else {
                    ToolResultContent(parts: [.literal(source)], compact: true, scope: scope)
                }
            }
        }
        if !details.result.isEmpty {
            ToolPreviewSection(title: details.isError ? Text("Error") : (needsResultLabel ? Text("Output") : nil), identifier: "transcript.toolOutput") {
                ToolResultContent(parts: details.result, compact: true,
                                  rendersTerminalOutput: toolFamily(activity.toolName ?? "") == .shell, scope: scope)
            }
        }
    }
}

struct InlineToolDetails {
    let arguments: JSONValue?
    let submittedSource: String?
    let result: [ToolPayload.Part]
    let isError: Bool

    @MainActor init(_ item: ItemModel, summary: ToolSummary?, intent: String?, completed: Bool, scope: SessionScope? = nil) {
        let payload = ToolPayload(item)
        arguments = Self.extraInput(payload.input, summary: summary, intent: intent)
        submittedSource = completed && item.toolName == "write_file" ? payload.input?["content"]?.stringValue : nil
        if let scope, item.toolName == "job_list" {
            result = payload.resultsFollowingAgentRows(in: scope, item: item)
        } else {
            result = Self.parts(payload, item: item, summary: summary)
        }
        isError = payload.isError
    }

    /// File operations, searches and shell commands already name their
    /// targets. For other tools, show the arguments behind the stated intent.
    private static func extraInput(_ input: JSONValue?, summary: ToolSummary?, intent: String?) -> JSONValue? {
        switch summary {
        case .mcp, .other, .job, nil:
            if case .object(var fields) = input {
                if let intent, fields["intent"]?.stringValue == intent { fields.removeValue(forKey: "intent") }
                return fields.isEmpty ? nil : .object(fields)
            }
            return input
        default:
            return nil
        }
    }

    private static func parts(_ payload: ToolPayload, item: ItemModel, summary: ToolSummary?) -> [ToolPayload.Part] {
        guard !payload.isError, payload.result.count == 1 else { return payload.result }
        switch summary {
        case .webFetch:
            if case .fetch(_, _, let text?) = ToolEvidence(item), text != item.output { return [.text(text)] }
        case .useSkill:
            if case .skill(let skill) = ToolEvidence(item) { return [.text(skill.instructions)] }
        default: break
        }
        return payload.result
    }
}

private struct ToolPreviewSection<Content: View>: View {
    let title: Text?
    let identifier: String
    @ViewBuilder let content: Content
    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            if let title { title.textStyle(.caption).foregroundStyle(Theme.inkSecondary) }
            content
                .environment(\.wrapsToolContent, true)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.leading, 28)
        .padding(.bottom, 8)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(identifier)
    }
}
