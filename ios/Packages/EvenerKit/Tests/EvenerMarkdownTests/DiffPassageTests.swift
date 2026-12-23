import EvenerMarkdown
import Foundation
import Testing

/// Where a passage of a diff's source lands among the rows its files show,
/// whose text has no markers and whose hunks name only their context.
@Suite struct DiffPassageTests {
    private static let source = """
        --- a/one
        +++ b/one
        @@ -1,2 +1,2 @@ func first()
         kept
        -gone
        +came
        --- a/two
        +++ b/two
        @@ -1 +1 @@
        -old
        +new
        """

    private func place(of words: String, in source: String = source) -> DiffPassage? {
        let found = (source as NSString).range(of: words)
        return UnifiedDiff(parsing: source).passage(found.location..<NSMaxRange(found), in: source)
    }

    @Test func aPassageLandsInItsRowsTextWithoutTheMarker() {
        #expect(place(of: "came") == DiffPassage(file: 0, row: 3, text: 0..<4))
        #expect(place(of: "gon") == DiffPassage(file: 0, row: 2, text: 0..<3))
        #expect(place(of: "ept") == DiffPassage(file: 0, row: 1, text: 1..<4))
        #expect(place(of: "new") == DiffPassage(file: 1, row: 2, text: 0..<3))
        #expect(place(of: "first") == DiffPassage(file: 0, row: 0, text: 5..<10))
    }

    @Test func aPassageOutsideARowsTextHasNoPlace() {
        for words in ["a/one", "-gone", "@@ -1,2", "kept\n-gone"] {
            #expect(place(of: words) == nil, "\(words.debugDescription)")
        }
    }

    @Test func crlfLineEndingsCountAsTheSourceSpellsThem() {
        let source = Self.source.replacingOccurrences(of: "\n", with: "\r\n")
        #expect(place(of: "came", in: source) == DiffPassage(file: 0, row: 3, text: 0..<4))
    }
}
