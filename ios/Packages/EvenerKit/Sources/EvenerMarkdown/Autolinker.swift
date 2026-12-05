import Foundation

/// Links bare URLs in inline text, following GFM's extended autolink rules
/// for web and FTP addresses and bare emails (the Markdown parser leaves GFM's
/// autolink extension off). Text that is already a link or is inline code is
/// left alone.
enum Autolinker {
    static func linkBareURLs(in text: inout AttributedString) {
        let string = String(text.characters).lowercased()
        guard string.contains("://") || string.contains("www.") || string.contains("@") else { return }
        let characters = Array(text.characters)
        var indices = Array(text.characters.indices)
        indices.append(text.endIndex)

        var position = 0
        while position < characters.count {
            guard let match = match(in: characters, at: position) else {
                position += 1
                continue
            }
            let range = indices[position]..<indices[match.end]
            if isLinkable(text[range]), let url = URL(string: match.prefix + String(characters[position..<match.end])) {
                text[range].link = url
            }
            position = match.end
        }
        if string.contains("@") {
            let source = String(text.characters)
            for email in source.matches(of: /[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)+/) {
                let offset = source.distance(from: source.startIndex, to: email.range.lowerBound)
                let range = indices[offset]..<indices[offset + email.output.count]
                if isLinkable(text[range]) { text[range].link = URL(string: "mailto:\(email.output)") }
            }
        }
    }

    private static func isLinkable(_ slice: AttributedSubstring) -> Bool {
        slice.runs.allSatisfy { run in
            run.link == nil && !(run.inlinePresentationIntent?.contains(.code) ?? false)
        }
    }

    private struct Match {
        /// Prepended to the matched text to form the URL.
        var prefix: String
        /// Index just past the URL's last character.
        var end: Int
    }

    private static let schemes: [(text: [Character], prefix: String)] = [
        (Array("https://"), ""),
        (Array("http://"), ""),
        (Array("ftp://"), ""),
        (Array("www."), "http://"),
    ]

    private static func match(in characters: [Character], at start: Int) -> Match? {
        if start > 0 {
            let before = characters[start - 1]
            guard before.isWhitespace || "*_~(".contains(before) else { return nil }
        }
        guard
            let scheme = schemes.first(where: { scheme in
                characters[start...].starts(with: scheme.text) { $0.lowercased() == $1.lowercased() }
            })
        else { return nil }

        let domainStart = start + scheme.text.count
        var domainEnd = domainStart
        while domainEnd < characters.count, isDomainCharacter(characters[domainEnd]) {
            domainEnd += 1
        }
        var end = domainEnd
        while end < characters.count, !characters[end].isWhitespace, characters[end] != "<" {
            end += 1
        }
        end = trimTrailingPunctuation(characters, start: start, end: end)

        // Trailing punctuation may have reached back into the domain
        // ("www.example.com.") or past it ("www.").
        guard end > domainStart else { return nil }
        domainEnd = min(domainEnd, end)
        guard isValidDomain(characters[domainStart..<domainEnd]) else { return nil }
        return Match(prefix: scheme.prefix, end: end)
    }

    private static func isDomainCharacter(_ character: Character) -> Bool {
        character.isLetter || character.isNumber || character == "-" || character == "_" || character == "."
    }

    /// Dot-separated labels; no empty label, and no underscore in the last two.
    private static func isValidDomain(_ domain: ArraySlice<Character>) -> Bool {
        let labels = domain.split(separator: ".", omittingEmptySubsequences: false)
        guard !domain.isEmpty, labels.allSatisfy({ !$0.isEmpty }) else { return false }
        return labels.suffix(2).allSatisfy { !$0.contains("_") }
    }

    private static func trimTrailingPunctuation(_ characters: [Character], start: Int, end: Int) -> Int {
        var end = end
        while end > start {
            let last = characters[end - 1]
            if "?!.,:*_~'\"".contains(last) {
                end -= 1
            } else if last == ")" {
                let opens = characters[start..<end].filter { $0 == "(" }.count
                let closes = characters[start..<end].filter { $0 == ")" }.count
                guard closes > opens else { break }
                end -= 1
            } else if last == ";", let ampersand = entityStart(characters, start: start, semicolon: end - 1) {
                end = ampersand
            } else {
                break
            }
        }
        return end
    }

    /// The index of the `&` when the text before `semicolon` is an entity-like `&name`.
    private static func entityStart(_ characters: [Character], start: Int, semicolon: Int) -> Int? {
        var index = semicolon - 1
        while index > start, characters[index].isLetter || characters[index].isNumber {
            index -= 1
        }
        return index < semicolon - 1 && characters[index] == "&" ? index : nil
    }
}
