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
    /// Keeps the session's jobs and agents loaded, so an id in prose can read as the title.
    @State private var observations: [ActivityObservation] = []

    func body(content: Content) -> some View {
        content.environment(\.markdownLinks) { source in
            guard let scope else { return MarkdownLinks.externalOnly(source) }
            let model = scope.thread.model
            let files = model.map { WorkingFile.linkingPaths(in: source, model: $0) } ?? source
            var titles: [String: String] = [:]
            for job in scope.activity.jobs.rows { titles[job.jobId] = shellJobTitle(job) }
            for delegate in scope.delegates.delegates.rows { titles[delegate.delegateId] = subagentTitle(delegate) }
            let linked = SessionEntityLink.linkingBareIDs(in: files, titles: titles)
            return MarkdownLinks.keepingLinks(in: linked) { url in
                if MarkdownLinks.isExternal(url) || SessionEntityLink(url.absoluteString) != nil { return true }
                return model.flatMap { WorkingFile(url: url, model: $0) } != nil
            }
        }
        .environment(\.openURL, OpenURLAction { url in
            opening?.cancel()
            if MarkdownLinks.isExternal(url) { return .systemAction }
            guard let scope else { return .discarded }
            if let link = SessionEntityLink(url.absoluteString) {
                opening = Task { await app.router.open(link, from: scope, fromBoard: fromBoard) }
            } else if let model = scope.thread.model, let file = WorkingFile(url: url, model: model) {
                app.router.push(.document(file), fromBoard: fromBoard ? scope.ref : nil)
            } else { return .discarded }
            return .handled
        })
        .onAppear {
            if let scope, observations.isEmpty {
                observations = [scope.activity.observe(.jobs), scope.delegates.observe(.delegates)]
            }
        }
        .onDisappear {
            opening?.cancel()
            observations = []
        }
    }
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
        if let findMatch, let marked = text.marking(findMatch, markdownSource: source, ground: Theme.onFill, ink: Theme.accentFill) {
            text = marked
        } else if !findWords.isEmpty {
            text = text.marking(findWords, ground: Theme.onFill, ink: Theme.accentFill)
        }
        return Text(text)
            .textStyle(style)
            .tint(linkInk)
            .textSelection(.enabled)
    }
}
