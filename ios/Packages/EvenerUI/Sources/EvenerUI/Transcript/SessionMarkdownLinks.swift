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

    func body(content: Content) -> some View {
        content.environment(\.markdownLinks) { source in
            guard let scope else { return MarkdownLinks.externalOnly(source) }
            // Plain prose need not observe the live thread. Only a file
            // destination depends on the session's current roots.
            let files = WorkingFile.linkingPaths(in: source, model: scope.thread.model)
            let linked = SessionEntityLink.linkingBareIDs(in: files)
            return MarkdownLinks.keepingLinks(in: linked) { url in
                if MarkdownLinks.isExternal(url) || SessionEntityLink(url.absoluteString) != nil { return true }
                return scope.thread.model.flatMap { WorkingFile(url: url, model: $0) } != nil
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
        .onDisappear { opening?.cancel() }
    }
}

/// Short, selectable Markdown that takes the surrounding session's destinations.
struct SessionMarkdownText: View {
    let source: String
    let style: TextStyle
    var findWords = ""
    let linkInk: Color
    @Environment(\.markdownLinks) private var links

    init(_ source: String, style: TextStyle = .message, findWords: String = "", linkInk: Color = Theme.accentInk) {
        self.source = source
        self.style = style
        self.findWords = findWords
        self.linkInk = linkInk
    }

    var body: some View {
        var text = links(MarkdownLinks.inline(source))
        for run in text.runs where run.link != nil {
            text[run.range].swiftUI.underlineStyle = Text.LineStyle(pattern: .solid, color: linkInk)
        }
        return Text(findWords.isEmpty ? text : text.marking(findWords, ground: Theme.onFill, ink: Theme.accentFill))
            .textStyle(style)
            .tint(linkInk)
            .textSelection(.enabled)
    }
}
