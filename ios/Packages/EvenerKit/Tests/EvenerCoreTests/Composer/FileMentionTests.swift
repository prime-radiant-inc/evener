import AppWireTypes
import Testing
@testable import EvenerCore

struct FileMentionTests {
    @Test func selectingAQuotedDirectoryKeepsTheCaretInsideForItsChildren() throws {
        let draft = "Inspect @So next"
        let caret = try #require(draft.firstIndex(of: "@")).utf16Offset(in: draft) + 3
        let mention = try #require(FileMention.at(String.Index(utf16Offset: caret, in: draft), in: draft))
        let folder = mention.inserting(FileSearchItem(path: "Source Files", kind: "dir"), in: draft)
        let child = try #require(FileMention.at(folder.caret, in: folder.text))
        #expect(child.query == "Source Files/")
        let result = child.inserting(FileSearchItem(path: "Source Files/view.swift", kind: "file"), in: folder.text)
        #expect(result.text == #"Inspect @"Source Files/view.swift" next"#)
        #expect(FileMention.at(result.caret, in: result.text) == nil)
    }

    @Test func completingMidTokenPreservesTheRestOfTheSentence() throws {
        let draft = "Inspect (@readme), then a@b.org"
        let caret = try #require(draft.firstIndex(of: "d"))
        let mention = try #require(FileMention.at(caret, in: draft))
        #expect(mention.query == "rea")
        let result = mention.inserting(FileSearchItem(path: "README.md", kind: "file"), in: draft)
        #expect(result.text == "Inspect (@README.md), then a@b.org")
        #expect(FileMention.at(draft.endIndex, in: draft) == nil)
    }
}
