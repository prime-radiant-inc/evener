import AppWireTypes
@testable import EvenerCore
import Testing

/// What a failed call's short preview takes from a structured result so a
/// nested error is never among what it leaves out.
@Suite struct FailedResultTests {
    @Test func anErrorIsFoundHoweverDeepItStands() {
        #expect(FailedResult.errorWords(in: ["results": [["title": "a"], ["detail": ["error": "boom\n"]]]]) == "boom")
        #expect(FailedResult.errorWords(in: ["error": ["code": 1, "message": "boom"]]) == "boom")
        // `error` and `stderr` outrank a `message` found sooner.
        #expect(FailedResult.errorWords(in: ["a": ["message": "note"], "b": ["stderr": "trace"]]) == "trace")
        #expect(FailedResult.errorWords(in: ["b": ["stderr": "trace", "error": "boom"]]) == "boom")
    }

    @Test func blankAndUnnamedValuesAreNoError() {
        #expect(FailedResult.errorWords(in: ["error": "  ", "stderr": .null, "other": "boom"]) == nil)
        #expect(FailedResult.errorWords(in: ["error": false, "items": ["boom"]]) == nil)
        #expect(FailedResult.errorWords(in: "boom") == nil)
    }

    @Test func itemsWithAnErrorTakePlacesFirstAndKeepTheirOrder() {
        let plain: JSONValue = ["title": "ok"]
        let note: JSONValue = ["message": "note"]
        let broken: JSONValue = ["error": "boom"]
        #expect(FailedResult.listed([plain, plain, plain, plain, broken], limit: 3) == [0, 1, 4])
        #expect(FailedResult.listed([note, plain, broken], limit: 1) == [2])
        #expect(FailedResult.listed([plain, plain], limit: 3) == [0, 1])
    }

    @Test func fieldsThatSayWhatWentWrongComeFirst() {
        let fields: [String: JSONValue] = ["a": 1, "message": "note", "nested": ["error": "boom"], "stderr": ""]
        #expect(FailedResult.orderedKeys(["a", "message", "nested", "stderr"], in: fields)
            == ["message", "nested", "stderr", "a"])
        // Of two fields that hold one, the surer error comes first.
        #expect(FailedResult.orderedKeys(["a", "b"], in: ["a": ["message": "note"], "b": ["error": "boom"]]) == ["b", "a"])
    }
}
