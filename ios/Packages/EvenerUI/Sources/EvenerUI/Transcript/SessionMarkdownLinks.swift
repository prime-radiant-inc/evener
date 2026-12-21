import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

extension View {
    func sessionMarkdownLinks(scope: SessionScope?, fromBoard: Bool = false) -> some View {
        modifier(SessionMarkdownLinks(scope: scope, fromBoard: fromBoard))
    }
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
            let files = model.map { WorkingFile.linkingPaths(in: source, model: $0) } ?? source
            var titles: [String: String] = [:]
            for job in scope.activity.jobs.rows { titles[job.jobId] = shellJobTitle(job) }
            for delegate in scope.delegates.delegates.rows { titles[delegate.delegateId] = subagentTitle(delegate) }
            let linked = SessionEntityLink.linkingBareIDs(in: files, titles: titles) { titleLists.request(for: scope) }
            return MarkdownLinks.keepingLinks(in: linked) { SessionLinkDestination($0, model: model) != nil }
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

/// Short, selectable Markdown that takes the surrounding session's destinations.
struct SessionMarkdownText: View {
    let source: String
    let style: TextStyle
    var findWords = ""
    let findMatch: TranscriptMatch?
    let linkInk: Color
    @Environment(\.markdownLinks) private var links

    init(_ source: String, style: TextStyle = .message, findWords: String = "", findMatch: TranscriptMatch? = nil, linkInk: Color = Theme.accentInk) {
        self.source = source
        self.style = style
        self.findWords = findWords
        self.findMatch = findMatch
        self.linkInk = linkInk
    }

    var body: some View {
        var text = links(MarkdownLinks.inline(source, tracksSource: findMatch != nil))
        for run in text.runs where run.link != nil {
            text[run.range].swiftUI.underlineStyle = Text.LineStyle(pattern: .solid, color: linkInk)
        }
        text = Self.marked(text, source: source, findMatch: findMatch, findWords: findWords)
        return Text(text)
            .textStyle(style)
            .tint(linkInk)
            .textSelection(.enabled)
    }

    /// A sent message marks every match alike, on `onFill` in `accentFill`
    /// ink; the current one is found by the Markdown runs, which marking the
    /// others splits, so it goes first.
    static func marked(_ text: AttributedString, source: String, findMatch: TranscriptMatch?, findWords: String) -> AttributedString {
        var text = text
        if let findMatch, let marked = text.marking(findMatch, markdownSource: source, ground: Theme.onFill, ink: Theme.accentFill) {
            text = marked
        }
        if !findWords.isEmpty {
            text = text.marking(findWords, ground: Theme.onFill, ink: Theme.accentFill)
        }
        return text
    }
}
