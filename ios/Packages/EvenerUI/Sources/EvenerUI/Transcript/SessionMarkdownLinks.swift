import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

extension View {
    func sessionMarkdownLinks(scope: SessionScope?, fromBoard: Bool = false) -> some View {
        modifier(SessionMarkdownLinks(scope: scope, fromBoard: fromBoard))
    }
}

extension MarkdownFileScan {
    init?(source: AttributedString, model: ThreadModel) {
        guard !model.cwd.isEmpty, !model.imageSessionId.isEmpty, WorkingFile.mayContainPath(source) else { return nil }
        self.init(source: source, context: [model.ref, model.imageSessionId, model.cwd, model.artifactsDir, model.scratchDir],
                  authored: { allowedLinks($0, model: model) }) {
            WorkingFile.linkingPaths(in: $0, model: model)
        }
    }
}

private func allowedLinks(_ source: AttributedString, model: ThreadModel?) -> AttributedString {
    MarkdownLinks.keepingLinks(in: source) { SessionLinkDestination($0, model: model) != nil }
}

private struct SessionMarkdownLinks: ViewModifier {
    let scope: SessionScope?
    let fromBoard: Bool
    @Environment(AppModel.self) private var app
    @State private var opening: Task<Void, Never>?
    @State private var titleLists = TitleLists()

    func body(content: Content) -> some View {
        content.environment(\.markdownLinks) { source in
            guard let scope else { return MarkdownLinks.externalOnly(source) }
            let model = scope.thread.model
            var titles: [String: String] = [:]
            for job in scope.activity.jobs.rows { titles[job.jobId] = shellJobTitle(job) }
            for delegate in scope.delegates.delegates.rows { titles[delegate.delegateId] = subagentTitle(delegate) }
            let linked = SessionEntityLink.linkingBareIDs(in: source, titles: titles) { titleLists.request(for: scope) }
            return allowedLinks(linked, model: model)
        }
        .environment(\.markdownFileScan) { source in
            guard let model = scope?.thread.model else { return nil }
            return MarkdownFileScan(source: source, model: model)
        }
        .environment(\.openURL, OpenURLAction { url in
            opening?.cancel()
            guard let scope else { return MarkdownLinks.isExternal(url) ? .systemAction : .discarded }
            switch SessionLinkDestination(url, model: scope.thread.model) {
            case .outside: return .systemAction
            case let .entity(link):
                opening = Task { await app.router.open(link, from: scope, fromBoard: fromBoard) }
            case let .file(file):
                app.router.push(.document(file), fromBoard: fromBoard ? scope.ref : nil)
            case nil: return .discarded
            }
            return .handled
        })
        .onDisappear {
            opening?.cancel()
            titleLists.release()
        }
    }
}

/// Loads a session's jobs and agents once a reply names one whose title is not
/// known yet, and keeps them until the conversation goes away. A conversation
/// with no such id reads nothing extra.
@MainActor
private final class TitleLists {
    private var observations: [ActivityObservation] = []

    /// Called while a view body renders, so the read starts after it.
    func request(for scope: SessionScope) {
        guard observations.isEmpty else { return }
        Task {
            guard observations.isEmpty else { return }
            observations = [scope.activity.observe(.jobs), scope.delegates.observe(.delegates)]
        }
    }

    func release() { observations = [] }
}

/// Short Markdown that takes the surrounding session's destinations. Its
/// text can be selected, except in a view with `markdownSelectionDisabled()`.
struct SessionMarkdownText: View {
    let source: String
    let style: TextStyle
    var findWords = ""
    /// The one match marked once Find has closed.
    let keptMatch: TranscriptMatch?
    let linkInk: Color

    init(_ source: String, style: TextStyle = .message, findWords: String = "", keptMatch: TranscriptMatch? = nil,
         linkInk: Color = Theme.accentInk) {
        self.source = source
        self.style = style
        self.findWords = findWords
        self.keptMatch = keptMatch
        self.linkInk = linkInk
    }

    var body: some View {
        // Marked before links resolve: a bare id's title replaces text that
        // Find's matches are located in.
        LinkedMarkdown(Self.marked(source, findWords: findWords, keptMatch: keptMatch)) { underlined($0) }
    }

    private func underlined(_ source: AttributedString) -> some View {
        var text = source
        for run in text.runs where run.link != nil {
            text[run.range].swiftUI.underlineStyle = Text.LineStyle(pattern: .solid, color: linkInk)
        }
        return Text(text)
            .passageLine(in: text)
            .textStyle(style)
            .tint(linkInk)
            .markdownSelection()
    }

    /// The rendered source with `keptMatch`, or else each of Find's matches,
    /// on `onFill` in `accentFill` ink. A sent message marks them alike. A match the
    /// rendered text does not show, such as one in a link's address, marks
    /// nothing.
    static func marked(_ source: String, findWords: String, keptMatch: TranscriptMatch? = nil) -> AttributedString {
        let matches = keptMatch.map { [$0] }
            ?? TranscriptMatch.occurrences(of: findWords, in: MarkdownLinks.searchable(source), block: "")
        var text = MarkdownLinks.inline(source, tracksSource: !matches.isEmpty)
        for case let range? in TranscriptMatch.inlineRanges(of: matches, in: text, markdownSource: source) {
            text[range].swiftUI.backgroundColor = Theme.onFill
            text[range].swiftUI.foregroundColor = Theme.accentFill
            if keptMatch != nil { text[range][PassageAttribute.self] = true }
        }
        return text
    }
}
