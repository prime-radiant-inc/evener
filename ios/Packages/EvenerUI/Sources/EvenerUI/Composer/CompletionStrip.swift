import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// Completion lives at the insertion point, including edits in the middle of a draft.
struct CompletionStrip: View {
    enum Target {
        case session(SessionScope)
        case launch(LaunchStore)
    }

    let target: Target
    @Binding var selection: TextSelection?
    let focused: Bool
    @Binding var problem: ComposerProblem?
    @State private var files: [FileSearchItem] = []
    @State private var filesFailed = false

    @State private var launchCatalog: [CatalogSelection] = []
    @State private var catalogFailed = false
    @ScaledMetric(relativeTo: .body) private var scaledRowHeight = Metrics.minimumTarget
    private let column = MarkColumn()
    @Environment(\.dockRoom) private var dockRoom
    @Environment(\.verticalSizeClass) private var verticalSizeClass

    private var rowHeight: CGFloat { max(Metrics.minimumTarget, scaledRowHeight) }

    private var visibleRows: Int {
        // Leave room for the draft field and a line of the transcript
        // when they share this height with completion.
        if let dockRoom, dockRoom.sharedWithTranscript {
            return min(5, max(2, Int(dockRoom.height / rowHeight) - 2))
        }
        return verticalSizeClass == .compact ? 2 : 5
    }

    private var text: String {
        switch target {
        case .session(let scope): scope.composer.draft.text
        case .launch(let launch): launch.prompt
        }
    }

    private var selections: [CatalogSelection] {
        switch target {
        case .session(let scope): scope.composer.draft.separateSelections
        case .launch(let launch): launch.selections
        }
    }

    private var mentions: [InputMention] {
        switch target {
        case .session(let scope): scope.composer.draft.mentions
        case .launch(let launch): launch.promptMentions
        }
    }

    private var controls: [SessionCommand] {
        guard case .session(let scope) = target, scope.composer.draft.acceptsSessionCommand,
              let range = tokenRange, range.lowerBound == text.startIndex else { return [] }
        let hasArgument = text[range.upperBound...].contains { !$0.isWhitespace }
        return SessionCommand.allCases.filter { (!hasArgument || $0.acceptsArgument) && scope.supports($0) }
    }

    private var launchContext: [String]? {
        guard case .launch(let launch) = target, token?.first == "/" else { return nil }
        return [launch.source, launch.cwd, launch.harness, launch.accessMode?.rawValue ?? "",
                launch.enabledPlugins == nil ? "default" : "explicit"] + (launch.enabledPlugins ?? [])
    }

    private func edit(_ text: String?, selection: CatalogSelection?) throws {
        switch target {
        case .session(let scope):
            if let selection { try scope.composer.toggleSelection(selection, updatingText: text) }
            else if let text { try scope.composer.setText(text) }
        case .launch(let launch):
            if let selection { launch.toggleSelection(selection, updatingText: text) }
            else if let text { launch.setPrompt(text) }
        }
    }
    private var caret: String.Index? {
        guard focused else { return nil }
        guard let selection else { return text.endIndex }
        guard case .selection(let range) = selection.indices, range.isEmpty, range.lowerBound <= text.endIndex else { return nil }
        return range.lowerBound
    }

    private var fileMention: FileMention? { caret.flatMap { FileMention.at($0, in: text) } }

    private var tokenRange: Range<String.Index>? {
        guard let caret else { return nil }
        let start = text[..<caret].lastIndex(where: \.isWhitespace).map { text.index(after: $0) } ?? text.startIndex
        guard start < caret, text[start] == "/" else { return nil }
        let end = text[caret...].firstIndex(where: \.isWhitespace) ?? text.endIndex
        if mentions.contains(where: { $0.range(in: text) == start..<end }) { return nil }
        return start..<end
    }

    private var token: String? { fileMention.map { "@" + $0.query } ?? tokenRange.map { String(text[$0]) } }
    private var catalog: [CatalogSelection] {
        guard case .session(let scope) = target else { return launchCatalog }
        guard let model = scope.thread.model else { return [] }
        return CatalogSelection.offered(
            skills: model.capabilities.skillInput ? model.skills : [],
            commands: model.capabilities.commandInput ? model.diagnostics?.commands ?? [] : [])
    }

    var body: some View {
        if !selections.isEmpty {
            ScrollView(.horizontal) {
                HStack {
                    ForEach(selections, id: \.self) { item in
                        Button {
                            do { try edit(nil, selection: item) } catch { problem = .draftNotSaved }
                        } label: {
                            Label("/" + item.name, systemImage: "xmark.circle")
                        }
                        .accessibilityHint("Remove from this message")
                        .accessibilityIdentifier("completion.selected." + item.name)
                    }
                }
            }
            .font(.caption).buttonStyle(.borderless).scrollIndicators(.hidden)
        }
        if case .launch(let launch) = target, launch.selectionsUnsupported {
            // The installed harness takes text only; the selection stays
            // removable while Start waits.
            Text("This harness accepts only text. Remove the selected skills or commands to start.",
                 comment: "Shown under the New session selections while an installed harness holds Start.")
                .font(.caption)
                .foregroundStyle(Theme.inkSecondary)
        }
        if let token {
            let query = String(token.dropFirst())
            let commands = controls.filter { matches($0.rawValue, query) }
            let offered = catalog.filter { matches($0.name, query) && !selections.contains($0) }
            let rows = token.first == "/" ? commands.count + offered.count + (catalogFailed ? 1 : 0) : files.count + (filesFailed ? 1 : 0)
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 0) {
                    if token.first == "/" {
                        ForEach(commands) { action in
                            Button {
                                _ = replaceToken(with: "/" + action.rawValue + (tokenRange?.upperBound == text.endIndex ? " " : ""))
                            } label: {
                                row(action.icon, Text(verbatim: "/" + action.rawValue))
                            }
                            .accessibilityIdentifier("completion.builtin." + action.rawValue)
                        }
                        ForEach(offered, id: \.self) { item in
                            Button {
                                let replacement = "/" + item.name + (tokenRange?.upperBound == text.endIndex ? " " : "")
                                _ = replaceToken(with: replacement, item: item)
                            } label: {
                                row(item.icon, Text(verbatim: "/" + item.name))
                            }
                            .accessibilityIdentifier("completion." + item.identifier)
                        }
                        if catalogFailed { row(nil, Text("Command catalog unavailable").foregroundStyle(Theme.inkSecondary)) }
                    } else {
                        ForEach(files, id: \.path) { item in
                            Button {
                                guard let mention = fileMention else { return }
                                let insertion = mention.inserting(item, in: text)
                                do {
                                    try edit(insertion.text, selection: nil)
                                    selection = TextSelection(insertionPoint: insertion.caret)
                                } catch { problem = .draftNotSaved }
                            } label: { row(item.kind == "dir" ? "folder" : "doc", Text(verbatim: item.path)) }
                            .accessibilityIdentifier("completion.file." + item.path)
                        }
                        if filesFailed { row(nil, Text("File search unavailable").foregroundStyle(Theme.inkSecondary)) }
                    }
                }
            }
            .frame(height: CGFloat(min(rows, visibleRows)) * rowHeight)
            .font(.body)
            .buttonStyle(.borderless)
            .accessibilityIdentifier("completion.results")
            .onDisappear {
                // A later mention never opens on these matches.
                files = []
                filesFailed = false
            }
            .task(id: launchContext) {
                guard case .launch(let launch) = target, launchContext != nil else { return }
                launchCatalog = []
                catalogFailed = false
                do {
                    let entries = try await launch.slashCatalog()
                    if !Task.isCancelled { launchCatalog = entries }
                } catch { if !Task.isCancelled { catalogFailed = true } }
            }
            .task(id: token) {
                guard !Task.isCancelled else { return }
                guard token.first == "@" else {
                    files = []
                    filesFailed = false
                    return
                }
                // What is shown stays until this query is answered, so the
                // list and the box under it hold still between keystrokes.
                do {
                    try await Task.sleep(for: .milliseconds(100))
                    let query = String(token.dropFirst())
                    let matches: [FileSearchItem]
                    switch target {
                    case .session(let scope): matches = try await scope.fileMatches(query)
                    case .launch(let launch): matches = try await launch.fileMatches(query)
                    }
                    if !Task.isCancelled {
                        files = matches
                        filesFailed = false
                    }
                } catch {
                    if !Task.isCancelled {
                        files = []
                        filesFailed = true
                    }
                }
            }
        }
    }

    /// A glyph in the mark column, then the words on the text edge. A row
    /// with no glyph keeps its words on that edge.
    private func row(_ symbol: String?, _ words: some View) -> some View {
        HStack(spacing: 0) {
            ZStack(alignment: .leading) {
                if let symbol {
                    Image(systemName: symbol)
                        .font(column.glyphFont)
                        .accessibilityHidden(true)
                }
            }
            .frame(width: column.width, alignment: .leading)
            words.lineLimit(1)
        }
        .foregroundStyle(Theme.ink)
        .frame(maxWidth: .infinity, minHeight: rowHeight, alignment: .leading)
        .contentShape(Rectangle())
    }

    private func matches(_ name: String, _ query: String) -> Bool {
        query.isEmpty || name.localizedCaseInsensitiveContains(query)
    }

    @discardableResult
    private func replaceToken(with replacement: String, item: CatalogSelection? = nil) -> Bool {
        guard let range = tokenRange else { return false }
        let offset = text.distance(from: text.startIndex, to: range.lowerBound) + replacement.count
        let next = text.replacingCharacters(in: range, with: replacement)
        do {
            if case .session(let scope) = target {
                if let item { try scope.composer.insertSelection(item, replacing: range, with: replacement) }
                else { try scope.composer.setText(next, replacing: NSRange(range, in: text)) }
            } else if case .launch(let launch) = target {
                if let item { launch.insertSelection(item, replacing: range, with: replacement) }
                else { launch.setPrompt(next, replacing: NSRange(range, in: text)) }
            }
            selection = TextSelection(insertionPoint: next.index(next.startIndex, offsetBy: offset))
            return true
        } catch { problem = .draftNotSaved; return false }
    }
}

private extension CatalogSelection {
    var icon: String {
        switch self {
        case .skill: ToolFamily.skill.symbol
        case .command: ToolFamily.shell.symbol
        }
    }
    var identifier: String {
        switch self {
        case .skill(let name): "skill." + name
        case .command(let name): "command." + name
        }
    }
}
