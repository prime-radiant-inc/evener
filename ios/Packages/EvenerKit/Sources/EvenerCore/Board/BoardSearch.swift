import AppWireTypes
import Foundation
import Observation

/// Session search from the Board: the hub's `evener/search` behind a
/// debounce. Port of `createSearchController` in
/// `mobile-native/src/board/boardSearch.ts`.
///
/// A changed query drops the last one's results and asks once typing has
/// rested. Only the newest request's answer lands. A failed search asks
/// again on the reconnect backoff while the query and connection stand
/// still; a new query or connection starts the count over.
@MainActor
@Observable
public final class BoardSearch {
    public static let debounce: Duration = .milliseconds(250)

    /// The trimmed query; empty when there is nothing to search for.
    public private(set) var query = ""
    /// The hub's answer for this query, nil until it lands.
    public private(set) var results: SearchResponse?
    /// This query's request is out.
    public private(set) var searching = false
    public private(set) var failed = false
    public private(set) var includesSubagents = false

    public typealias Search = @MainActor (SearchParams) async throws -> SearchResponse

    @ObservationIgnored private let search: Search
    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored var projectSearchChanged: (() -> Void)?
    @ObservationIgnored private var connected = false
    @ObservationIgnored private var request = 0
    @ObservationIgnored private var failures = 0
    @ObservationIgnored private var pending: Task<Void, Never>?
    /// `pending` is the wait for typing to rest, not a request.
    @ObservationIgnored private var resting = false

    init(search: @escaping Search, clock: any SessionClock) {
        self.search = search
        self.clock = clock
    }

    public convenience init(session: HubSession) {
        self.init(search: { [weak session] params in
            guard let session else { throw CancellationError() }
            return try await session.call(.evenerSearch, params)
        }, clock: session.clock)
    }

    public func setIncludesSubagents(_ include: Bool) {
        guard include != includesSubagents else { return }
        abandon()
        includesSubagents = include
        results = nil
        searching = false
        failed = false
        if !query.isEmpty { askOnceTypingRests() }
    }

    /// The search field's text.
    public func setQuery(_ text: String) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed != query else { return }
        let changedScope = query.isEmpty != trimmed.isEmpty
        abandon()
        query = trimmed
        results = nil
        searching = false
        failed = false
        if changedScope { projectSearchChanged?() }
        guard !trimmed.isEmpty else { return }
        askOnceTypingRests()
    }

    /// What the hub holds may have changed, as when it says its navigation
    /// moved or a session was archived from here: ask for the same query
    /// again once things rest. The results shown stay until the new answer
    /// replaces them.
    public func refresh() {
        guard !query.isEmpty, !resting else { return }
        askOnceTypingRests()
    }

    /// Asks for the query once `debounce` has passed with no new query. A
    /// request still out is left to finish, and its answer is dropped once
    /// the new one goes.
    private func askOnceTypingRests() {
        resting = true
        pending = Task { [weak self, clock] in
            do { try await clock.sleep(for: Self.debounce) } catch { return }
            self?.ask()
        }
    }

    /// The connection became ready (true) or went away (false). A new
    /// connection asks for the current query at once; a failure belonged to
    /// the old one.
    public func connectionChanged(ready: Bool) {
        connected = ready
        abandon()
        searching = false
        failed = false
        ask()
    }

    private func abandon() {
        pending?.cancel()
        pending = nil
        resting = false
        request += 1
        failures = 0
    }

    private func ask() {
        pending = nil
        resting = false
        guard connected, !query.isEmpty else { return }
        request += 1
        let request = request
        let params = SearchParams(query: query, sessionKind: includesSubagents ? "all" : "root")
        searching = true
        failed = false
        pending = Task { [weak self] in
            guard let self else { return }
            do {
                let answer = try await search(params)
                guard request == self.request else { return }
                results = answer
                searching = false
                failures = 0
            } catch {
                guard request == self.request else { return }
                searching = false
                failed = true
                failures += 1
                do { try await clock.sleep(for: RetryBackoff.delay(afterFailures: failures)) } catch { return }
                guard request == self.request else { return }
                ask()
            }
        }
    }

    // MARK: Results

    /// The session results, grouped: live rows first, a matched live parent
    /// followed by its subagent hits, then the past groups, each
    /// matching subagent under its top-level session's row. A live session
    /// shows once, as its live result. `liveOnly` keeps live rows alone.
    ///
    /// A live session the hub files as archived is not on the Board's Live
    /// list, so it is listed with the past ones, ahead of them as the
    /// newest, and its row says it is archived.
    public func sessionResults(liveOnly: Bool = false, knownRoots: Set<String> = []) -> [SearchResultRow] {
        guard let results else { return [] }
        let confirmedRoots = knownRoots.union(results.live.filter { !$0.isSubagent && $0.topLevel == nil }.map(\.ref))
        let matches = results.inSessions.filter { row in
            includesSubagents || (!row.isSubagent && row.topLevel == nil
                && (results.sessionKind == "root" || confirmedRoots.contains(row.ref)))
        }
        let messages = Dictionary(matches.map { ($0.ref, $0) }, uniquingKeysWith: { first, _ in first })
        var seenTitles = Set<String>()
        let titles = (results.live + results.past).filter {
            (includesSubagents || (!$0.isSubagent && $0.topLevel == nil)) && seenTitles.insert($0.ref).inserted
        }
        func withMessages(_ title: SearchResult) -> SearchResult {
            guard let message = messages[title.ref] else { return title }
            var row = title
            row.hits = message.hits
            row.hitCount = message.hitCount
            return row
        }
        let liveRefs = Set(results.live.map(\.ref))
        let titleRefs = Set(titles.map(\.ref))
        let admitted = titles.map(withMessages)
        let live = admitted.filter { liveRefs.contains($0.ref) && !$0.archived }
        var seen = Set(live.map(\.ref))
        let rest = liveOnly ? [] : (admitted + matches.filter { !titleRefs.contains($0.ref) }).filter {
            seen.insert($0.ref).inserted
        }
        let grouped = Self.group(live: live, past: rest)
        return grouped.live + grouped.past
    }

    /// An older hub does not stamp a root-only response. Keep its unclassified
    /// transcript hits out of the default results, even when the hub capped the set.
    public func hasUnconfirmedRootScope(knownRoots: Set<String> = []) -> Bool {
        guard let results, results.sessionKind.isEmpty else { return false }
        let confirmed = knownRoots.union(results.live.filter { !$0.isSubagent && $0.topLevel == nil }.map(\.ref))
        return results.inSessions.contains { !$0.isSubagent && $0.topLevel == nil && !confirmed.contains($0.ref) }
    }

    /// The loaded projects whose name or working directory holds the query,
    /// ignoring case, with exact hits first. The hub's search has no
    /// project hits, so this reads the Board's own catalog.
    public func projectResults(in projects: [NavigationProjectSummary]) -> [NavigationProjectSummary] {
        let needle = query.lowercased()
        guard !needle.isEmpty else { return [] }
        var exact: [NavigationProjectSummary] = []
        var partial: [NavigationProjectSummary] = []
        for project in projects {
            if isExactMatch(project) {
                exact.append(project)
            } else if project.name.lowercased().contains(needle) || matchesWorkingDir(project, needle) {
                partial.append(project)
            }
        }
        return exact + partial
    }

    private func matchesWorkingDir(_ project: NavigationProjectSummary, _ needle: String) -> Bool {
        project.workingDir.lowercased().contains(needle)
            || project.members.contains { !$0.workingDir.isEmpty && $0.workingDir.lowercased().contains(needle) }
    }

    public func isExactMatch(_ project: NavigationProjectSummary) -> Bool {
        guard !query.isEmpty else { return false }
        if project.name.caseInsensitiveCompare(query) == .orderedSame
            || project.workingDir.caseInsensitiveCompare(query) == .orderedSame
        {
            return true
        }
        return project.members.contains {
            !$0.workingDir.isEmpty && $0.workingDir.caseInsensitiveCompare(query) == .orderedSame
        }
    }

    /// A result's state, in the Board's precedence. A result carries no
    /// seen state, so it never carries the unread dot.
    public static func state(of result: SearchResult) -> BoardState {
        Attention.state(
            result.state, AttentionFacts(askPending: result.askPending, approvalPending: result.approvalPending, awaitingAnswer: result.awaitingAnswer))
    }

    /// Orders a search response's rows for grouped rendering. Port of
    /// `groupSearchResults` in `appwire-client/typescript/searchGrouping.ts`:
    /// a subagent nests under its top-level session's own row when the
    /// response carries it, else under an anchor made from the subagent's
    /// `topLevel`. A group renders at its first member's place.
    static func group(live: [SearchResult], past: [SearchResult]) -> (live: [SearchResultRow], past: [SearchResultRow]) {
        let liveRefs = Set(live.map(\.ref))
        let liveRoots = live.filter { $0.topLevel == nil }
        let rootRefs = Set(liveRoots.map(\.ref))
        let grouped = live.filter { $0.topLevel != nil } + past
        var anchorRows: [String: SearchResult] = [:]
        var childrenByAnchor: [String: [SearchResult]] = [:]
        var liveChildren: [String: [SearchResult]] = [:]
        for row in grouped {
            guard let topLevel = row.topLevel else {
                anchorRows[row.ref] = row
                continue
            }
            if rootRefs.contains(topLevel.ref) {
                liveChildren[topLevel.ref, default: []].append(row)
            } else {
                childrenByAnchor[topLevel.ref, default: []].append(row)
            }
        }
        var liveRows: [SearchResultRow] = []
        for row in liveRoots {
            liveRows.append(SearchResultRow(result: row, nested: row.isSubagent, indirect: false, live: true))
            for child in liveChildren[row.ref] ?? [] {
                liveRows.append(SearchResultRow(result: child, nested: true, indirect: false, live: liveRefs.contains(child.ref)))
            }
        }
        var pastRows: [SearchResultRow] = []
        var opened: Set<String> = []
        func openGroup(_ ref: String, _ topLevel: SearchTopLevel?) {
            guard opened.insert(ref).inserted else { return }
            if let anchor = anchorRows[ref] {
                pastRows.append(SearchResultRow(result: anchor, nested: false, indirect: false))
            } else if let topLevel {
                pastRows.append(SearchResultRow(result: anchorRow(topLevel), nested: false, indirect: true))
            }
            for child in childrenByAnchor[ref] ?? [] {
                pastRows.append(SearchResultRow(result: child, nested: true, indirect: false, live: liveRefs.contains(child.ref)))
            }
        }
        for row in grouped {
            if let topLevel = row.topLevel {
                if rootRefs.contains(topLevel.ref) { continue }
                openGroup(topLevel.ref, topLevel)
            } else if childrenByAnchor[row.ref] != nil {
                openGroup(row.ref, nil)
            } else {
                pastRows.append(SearchResultRow(result: row, nested: row.isSubagent, indirect: false))
            }
        }
        return (liveRows, pastRows)
    }

    private static func anchorRow(_ topLevel: SearchTopLevel) -> SearchResult {
        SearchResult(
            id: topLevel.id, title: topLevel.title, project: topLevel.project, state: topLevel.state,
            age: topLevel.age, ref: topLevel.ref, askPending: topLevel.askPending,
            approvalPending: topLevel.approvalPending, awaitingAnswer: topLevel.awaitingAnswer)
    }
}

/// Tags the run of a result's preview that matched the query. The kit holds
/// no colours: the view that draws the preview decides how a match looks.
public enum SearchMatchAttribute: AttributedStringKey {
    public typealias Value = Bool
    public static let name = "EvenerCore.SearchMatch"
}

/// One row of grouped search results.
public struct SearchResultRow: Hashable, Sendable {
    /// The session's own match row, or an anchor made from a subagent's
    /// `topLevel` when the session has no row of its own.
    public let result: SearchResult
    /// A matching subagent, shown inside its group.
    public let nested: Bool
    /// An anchor whose own session did not match: its subagents did.
    public let indirect: Bool
    /// The session is on the Board's Live list: live and not archived.
    public var live = false

    public var firstHit: SearchHit? {
        result.hits.first { !$0.transcriptKey.isEmpty && $0.snippet.contains(where: \.match) }
            ?? result.hits.first { !$0.transcriptKey.isEmpty }
    }

    /// A narrow result row gives the match priority over surrounding context.
    /// Parsing inline Markdown removes link destinations without making links
    /// inside the row independently actionable.
    public var hitPreview: AttributedString? {
        guard let hit = firstHit else { return nil }
        // Each matched part is fenced by markers that no whitespace handling
        // touches, so its place in the displayed text is read back after the
        // text is flattened. The fences are found by scalar: a closing fence
        // before a combining accent joins it into one Character.
        let open: Unicode.Scalar = "\u{E000}"
        let close: Unicode.Scalar = "\u{E001}"
        func flattened(_ text: String) -> String {
            text.split(whereSeparator: \.isWhitespace).joined(separator: " ")
        }
        func plain(_ text: String) -> String {
            let decoded = try? AttributedString(markdown: text, options: .init(interpretedSyntax: .inlineOnlyPreservingWhitespace))
            return flattened(decoded.map { String($0.characters) } ?? text)
        }
        // The fences go round the part's words, with its edge whitespace outside.
        func fence(_ part: SearchSnippetPart) -> String {
            guard part.match, let first = part.text.firstIndex(where: { !$0.isWhitespace }),
                let last = part.text.lastIndex(where: { !$0.isWhitespace })
            else { return part.text }
            return "\(part.text[..<first])\(open)\(part.text[first...last])\(close)\(part.text[part.text.index(after: last)...])"
        }
        let literal = hit.snippet.map(\.text).joined()
        let fenced = hit.snippet.map(fence).joined()
        /// Spans of scalar offsets as ranges of `display`'s Characters,
        /// widened to whole Characters.
        func covering(_ spans: [Range<Int>], in display: [Character]) -> [Range<Int>] {
            var starts: [Int] = []
            var total = 0
            for character in display {
                starts.append(total)
                total += character.unicodeScalars.count
            }
            return spans.compactMap { span -> Range<Int>? in
                guard let first = starts.lastIndex(where: { $0 <= span.lowerBound }),
                    let last = starts.lastIndex(where: { $0 < span.upperBound })
                else { return nil }
                return first..<(last + 1)
            }
        }
        /// The hub's word rule (hubcore.IsIndexWordRune): letters and digits.
        /// A combining mark is neither, so it ends a word.
        func isWordScalar(_ scalar: Unicode.Scalar?) -> Bool {
            switch scalar?.properties.generalCategory {
            case .uppercaseLetter, .lowercaseLetter, .titlecaseLetter, .modifierLetter, .otherLetter, .decimalNumber: true
            default: false
            }
        }
        /// The text without its fences, and each fenced span as a range of
        /// Characters.
        func unfenced(_ text: String) -> (display: [Character], matches: [Range<Int>]) {
            var scalars = String.UnicodeScalarView()
            var spans: [Range<Int>] = []
            var start: Int?
            for scalar in text.unicodeScalars {
                if scalar == open {
                    start = scalars.count
                } else if scalar == close {
                    if let from = start, scalars.dropFirst(from).contains(where: { !$0.properties.isWhitespace }) {
                        spans.append(from..<scalars.count)
                    }
                    start = nil
                } else {
                    scalars.append(scalar)
                }
            }
            let display = Array(String(scalars))
            return (display, covering(spans, in: display))
        }
        var (display, matches) = unfenced(plain(fenced))
        let direct = plain(literal)
        if String(display) != direct {
            // The fences changed how Markdown read the text (an address in
            // angle brackets stops being an autolink): show what the text
            // alone reads as, and find each matched part in order.
            // The hub matches whole words only, so a candidate inside a
            // longer word is passed over.
            display = Array(direct)
            let scalars = direct.unicodeScalars
            var spans: [Range<Int>] = []
            var cursor = direct.startIndex
            for part in hit.snippet where part.match {
                let term = plain(part.text)
                guard !term.isEmpty else { continue }
                while let found = direct.range(of: term, options: [.caseInsensitive, .literal], range: cursor..<direct.endIndex) {
                    if !isWordScalar(scalars[..<found.lowerBound].last), !isWordScalar(scalars[found.upperBound...].first) {
                        let from = scalars.distance(from: scalars.startIndex, to: found.lowerBound)
                        spans.append(from..<(from + scalars.distance(from: found.lowerBound, to: found.upperBound)))
                        cursor = found.upperBound
                        break
                    }
                    cursor = scalars.index(after: found.lowerBound)
                }
            }
            matches = covering(spans, in: display)
        }
        if matches.isEmpty, hit.snippet.contains(where: \.match) {
            // A token may have matched a Markdown destination discarded by the parser.
            (display, matches) = unfenced(flattened(fenced))
        }
        guard !display.isEmpty else { return nil }
        let mark = matches.first?.lowerBound ?? 0
        let keptFrom = max(0, mark - 16)
        let keptTo = min(display.count, mark + 112)
        let leading = keptFrom > 0 ? "…" : ""
        let trailing = keptTo < display.count ? "…" : ""
        var preview = AttributedString(leading + String(display[keptFrom..<keptTo]) + trailing)
        for match in matches {
            let from = max(match.lowerBound, keptFrom) - keptFrom + leading.count
            let to = min(match.upperBound, keptTo) - keptFrom + leading.count
            guard from < to else { continue }
            let start = preview.characters.index(preview.startIndex, offsetBy: from)
            let end = preview.characters.index(preview.startIndex, offsetBy: to)
            preview[start..<end][SearchMatchAttribute.self] = true
        }
        return preview
    }
}
