import Foundation

public enum MarkdownLinks {
    /// The browser Markdown renderer's external schemes. Entity and served
    /// file links require the session that owns the prose.
    public static func isExternal(_ url: URL) -> Bool {
        switch url.scheme?.lowercased() {
        case "http", "https", "ftp", "ftps": url.host?.isEmpty == false
        case "mailto", "tel", "callto", "sms", "cid", "xmpp", "matrix": !url.absoluteString.hasSuffix(":")
        default: false
        }
    }

    public static func externalOnly(_ text: AttributedString) -> AttributedString {
        keepingLinks(in: text, where: isExternal)
    }

    public static func keepingLinks(in text: AttributedString, where accepts: (URL) -> Bool) -> AttributedString {
        var result = text
        for run in text.runs {
            if let url = run.link, !accepts(url) { result[run.range].link = nil }
        }
        return result
    }

    /// Links in an editable note, labeled in the order the author wrote them.
    public static func destinations(in text: AttributedString) -> [(url: URL, label: String)] {
        var seen: Set<URL> = []
        return text.runs[\.link].compactMap { url, range in
            guard let url, seen.insert(url).inserted else { return nil }
            return (url, String(text[range].characters))
        }
    }

    /// `source` as Find reads a sent message: a line break inside inline code,
    /// which `inline` draws as a space, is a space, and then every CRLF is a
    /// LF. Any other source is returned as it is.
    public static func searchable(_ source: String) -> String {
        // Find reads every sent message on each key, and few need parsing.
        guard source.contains("`"), source.contains(where: \.isNewline) else { return source }
        let lines = source.replacingOccurrences(of: "\r\n", with: "\n")
        let text = inline(lines, tracksSource: true)
        var result = ""
        var copied = lines.startIndex
        var changed = false
        for run in text.runs where run.inlinePresentationIntent?.contains(.code) == true {
            guard let position = run.markdownSourcePosition, let span = Range<String.Index>(position, in: lines),
                  span.lowerBound >= copied, lines[span].contains(where: \.isNewline) else { continue }
            result += lines[copied..<span.lowerBound]
            result += String(lines[span].map { $0.isNewline ? " " : $0 })
            copied = span.upperBound
            changed = true
        }
        return changed ? result + lines[copied...] : source
    }

    /// Inline prose in a message bubble, question or notice keeps the author's line breaks.
    public static func inline(_ source: String, tracksSource: Bool = false) -> AttributedString {
        // Foundation's source positions drift by one for each CRLF before them.
        let source = source.replacingOccurrences(of: "\r\n", with: "\n")
        let options = AttributedString.MarkdownParsingOptions(
            interpretedSyntax: .inlineOnlyPreservingWhitespace, appliesSourcePositionAttributes: tracksSource)
        var text = (try? AttributedString(markdown: source, options: options)) ?? AttributedString(source)
        Autolinker.linkBareURLs(in: &text)
        return text
    }
}
