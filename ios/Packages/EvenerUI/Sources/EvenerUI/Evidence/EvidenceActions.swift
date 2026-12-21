import EvenerCore
import EvenerMarkdown
import SwiftUI

/// What the evidence screen offers to copy and to share.
struct EvidenceActions {
    struct Copy {
        let label: LocalizedStringResource
        let text: String
    }

    var copies: [Copy] = []
    /// The text Share hands on: the part of the evidence a person would
    /// send someone.
    var share: String?

    init(_ evidence: ToolEvidence, item: ItemModel) {
        switch evidence {
        case .housekeeping(let fields):
            switch fields.change {
            case .note(let note): add("Copy note", note)
            case .addedURL(let url, _, _): add("Copy link", url)
            case .removedURL(let id): add("Copy entry ID", id)
            case .compaction(let note, let instructions, let skills):
                add("Copy note", note)
                add("Copy instructions", instructions)
                add("Copy skills", skills?.joined(separator: "\n"))
            }
            add("Copy intent", fields.intent)
            if !fields.additionalArguments.isEmpty { add("Copy additional arguments", readableJSON(.object(fields.additionalArguments))) }
            add("Copy arguments", fields.rawArguments)
            add("Copy output", fields.output)
            share = copies.first?.text
        case .edit(let path, let diff, _):
            add(Self.copyPath, path)
            add(Self.copyDiff, diff.patchText)
            share = diff.patchText
        case .patch(let files, let diff, _):
            add(files.count > 1 ? Self.copyPaths : Self.copyPath, files.joined(separator: "\n"))
            add(Self.copyDiff, diff.patchText)
            share = diff.patchText
        case .written(let path, let content):
            add(Self.copyPath, path)
            add(Self.copyContents, content)
            if case .completionReceipt(let receipt)? = ToolPayload(item).result.first {
                add("Copy recorded result", receipt)
            }
            share = content
        case .command(let command):
            let output = TerminalOutput(parsing: command.output.text).plainText
            add(LocalizedStringResource("Copy command", comment: "Menu item: copies the command a tool call ran."), command.command)
            add(LocalizedStringResource("Copy output", comment: "Menu item: copies what a command printed."), output)
            share = output.isEmpty ? command.command : "$ \(command.command)\n\(output)"
        case .file(let path, let content, _):
            add(Self.copyPath, path)
            add(Self.copyContents, content)
            share = content ?? path
        case .search(let search):
            let results = search.lines.joined(separator: "\n")
            add(LocalizedStringResource("Copy pattern", comment: "Menu item: copies what a search looked for."), search.pattern)
            // The head shows this folder in a line that cannot be selected.
            add(Self.copyPath, search.placeBesidePattern)
            add(LocalizedStringResource("Copy results", comment: "Menu item: copies what a search found."), results)
            share = results.isEmpty ? nil : results
        case .fetch(let url, _, let text):
            add(LocalizedStringResource("Copy address", comment: "Menu item: copies the address a tool call fetched."), url)
            add(LocalizedStringResource("Copy page text", comment: "Menu item: copies the text a web fetch returned."), text)
            share = url ?? text
        case .skill(let skill):
            add(LocalizedStringResource("Copy instructions", comment: "Menu item: copies a skill's instructions."), skill.instructions)
            share = skill.instructions
        case .taskList(_, let tasks):
            let plan = tasks?.map(\.description).joined(separator: "\n")
            add(LocalizedStringResource("Copy plan", comment: "Menu item: copies the tasks of a task list."), plan)
            share = plan
        case .questions(let questions):
            let text = questions.map(\.question).joined(separator: "\n\n")
            add(LocalizedStringResource("Copy questions", comment: "Menu item: copies the questions the agent asked."), text)
            share = text
        case .watch(_, let state):
            let json = readableJSON(state)
            add(Self.copyJSON, json)
            share = json
        case .raw(let arguments, let output):
            add(LocalizedStringResource("Copy arguments", comment: "Menu item: copies a tool call's arguments."), arguments)
            add(LocalizedStringResource("Copy output", comment: "Menu item: copies a tool call's output."), output)
            share = output ?? arguments
        }
        if share?.isEmpty == true { share = nil }
    }

    private mutating func add(_ label: LocalizedStringResource, _ text: String?) {
        guard let text, !text.isEmpty else { return }
        copies.append(Copy(label: label, text: text))
    }

    private static let copyPath = LocalizedStringResource("Copy path", comment: "Menu item: copies the path of the file a tool call acted on.")
    private static let copyPaths = LocalizedStringResource("Copy paths", comment: "Menu item: copies the paths of the files a patch changed.")
    private static let copyDiff = LocalizedStringResource("Copy diff", comment: "Menu item: copies a change as a diff.")
    private static let copyContents = LocalizedStringResource("Copy contents", comment: "Menu item: copies the contents of a file.")
    private static let copyJSON = LocalizedStringResource("Copy JSON", comment: "Menu item: copies a value as JSON.")
}

/// Copy and Share in the evidence screen's bar.
struct EvidenceToolbar: ToolbarContent {
    let actions: EvidenceActions

    var body: some ToolbarContent {
        if !actions.copies.isEmpty {
            ToolbarItem(placement: .primaryAction) {
                Menu {
                    ForEach(actions.copies.indices, id: \.self) { index in
                        let copy = actions.copies[index]
                        CopyMenuItem(copy.label, text: copy.text)
                    }
                } label: {
                    Label {
                        Text("Copy", comment: "Toolbar menu on the evidence screen: copies part of the evidence.")
                    } icon: {
                        Image(systemName: "doc.on.doc")
                    }
                }
                .accessibilityIdentifier("evidence.copy")
            }
        }
        if let share = actions.share {
            ToolbarItem(placement: .primaryAction) {
                ShareLink(item: share) {
                    Label {
                        Text("Share", comment: "Toolbar button: shares the evidence.")
                    } icon: {
                        Image(systemName: "square.and.arrow.up")
                    }
                }
                .accessibilityIdentifier("evidence.share")
            }
        }
    }
}
