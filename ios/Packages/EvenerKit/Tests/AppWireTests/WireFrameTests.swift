import Foundation
import Testing

@testable import AppWire

@Suite struct WireFrameTests {
    private func split(_ text: String) -> WireFrame? {
        WireFrame(Data(text.utf8))
    }

    private func member(_ frame: WireFrame, _ member: WireFrame.Member) -> String? {
        frame.raw(member).map { String(decoding: $0, as: UTF8.self) }
    }

    @Test func splitsAResponseIntoRawMembers() throws {
        let frame = try #require(split(#"{"id":7,"result":{"a":1,"b":[true,null]}}"#))
        #expect(frame.integerID == 7)
        #expect(member(frame, .result) == #"{"a":1,"b":[true,null]}"#)
        #expect(frame.raw(.method) == nil)
        #expect(frame.raw(.params) == nil)
        #expect(frame.raw(.error) == nil)
    }

    @Test func splitsANotification() throws {
        let frame = try #require(split(#"{"method":"thread/started","params":{"thread":{"id":"t1"}}}"#))
        #expect(frame.method == "thread/started")
        #expect(frame.integerID == nil)
        #expect(member(frame, .params) == #"{"thread":{"id":"t1"}}"#)
    }

    @Test func splitsAnErrorEnvelope() throws {
        let frame = try #require(
            split(#"{"id":3,"error":{"code":-32600,"message":"no","data":{"evenerErrorInfo":"upgradeRequired"}}}"#))
        #expect(frame.integerID == 3)
        #expect(member(frame, .error) == #"{"code":-32600,"message":"no","data":{"evenerErrorInfo":"upgradeRequired"}}"#)
    }

    @Test func ignoresMemberNamesInsideStringsAndNestedValues() throws {
        let text = #"{"params":{"id":99,"text":"\"id\":5, \"method\":\"x\" \\","list":[{"result":1},"]}"]},"method":"m"}"#
        let frame = try #require(split(text))
        #expect(frame.integerID == nil)
        #expect(frame.raw(.result) == nil)
        #expect(frame.method == "m")
        #expect(member(frame, .params) == #"{"id":99,"text":"\"id\":5, \"method\":\"x\" \\","list":[{"result":1},"]}"]}"#)
    }

    @Test func toleratesWhitespaceEverywhere() throws {
        let frame = try #require(split(" \n\t{ \"id\" :\r\n 12 , \"result\"\t:  [ 1 , { } ]  \n} \n"))
        #expect(frame.integerID == 12)
        #expect(member(frame, .result) == "[ 1 , { } ]")
    }

    @Test func keepsUnicodeBytesIntact() throws {
        let text = #"{"method":"note/édité","params":{"s":"日本語 🎉 é 🎉"}}"#
        let frame = try #require(split(text))
        #expect(frame.method == "note/édité")
        #expect(member(frame, .params) == #"{"s":"日本語 🎉 é 🎉"}"#)
    }

    @Test func decodesEscapedMemberNamesAndMethods() throws {
        let frame = try #require(split(#"{"id":4,"method":"a\/b"}"#))
        #expect(frame.integerID == 4)
        #expect(frame.method == "a/b")
    }

    @Test func decodesAScalarMemberStraightFromTheBytes() throws {
        struct Point: Decodable, Equatable {
            let x: Int
            let y: Int
        }
        let frame = try #require(split(#"{"id":1,"result":{"x":3,"y":-4}}"#))
        #expect(try frame.decode(Point.self, from: .result) == Point(x: 3, y: -4))
    }

    @Test(arguments: [
        "",
        "[]",
        "42",
        "\"str\"",
        "null",
        "{",
        #"{"id":1"#,
        #"{"id":1,}"#,
        #"{"id" 1}"#,
        #"{"id":1}x"#,
        #"{"id":"unterminated}"#,
        #"{"params":{"a":[1,2}}"#,
        #"{"params":{"a":1]}"#,
    ])
    func rejectsAnythingButOneWellFormedObject(text: String) {
        #expect(split(text) == nil)
    }

    @Test func leavesANonIntegerIDUnmatched() throws {
        #expect(try #require(split(#"{"id":"7","result":{}}"#)).integerID == nil)
        #expect(try #require(split(#"{"id":7.5,"result":{}}"#)).integerID == nil)
        #expect(try #require(split(#"{"id":null,"result":{}}"#)).integerID == nil)
    }

    @Test func lastDuplicateMemberWins() throws {
        let frame = try #require(split(#"{"id":1,"id":2,"result":{}}"#))
        #expect(frame.integerID == 2)
    }
}
