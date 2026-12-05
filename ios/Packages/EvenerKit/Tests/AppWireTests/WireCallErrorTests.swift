import AppWire
import AppWireTypes
import Foundation
import Testing

@Suite struct WireCallErrorTests {
    private func decoded(_ json: String) throws -> WireCallError {
        try JSONDecoder().decode(WireCallError.self, from: Data(json.utf8))
    }

    @Test func dataDecodesAsTheGeneratedErrorData() throws {
        let error = try decoded(
            #"{"code":-32013,"message":"m","data":{"evenerErrorInfo":"conflict","clientMutationId":"m-1","mutationOutcome":"notAccepted","retryDisposition":"none","cause":"journaledRejection"}}"#
        )
        let data = try #require(error.errorData)
        #expect(data.evenerErrorInfo == .conflict)
        #expect(data.cause == ErrorCause.journaledRejection)
        #expect(error.evenerErrorInfo == ErrorInfo.conflict.rawValue)
        #expect(error.clientMutationId == "m-1")
        let outcome: AppWireTypes.MutationOutcome? = error.mutationOutcome
        #expect(outcome == .notAccepted)
        let disposition: AppWireTypes.RetryDisposition? = error.retryDisposition
        #expect(disposition == .noneValue)
    }

    /// A disposition of none is a value, so it is never mistaken for an
    /// absent one.
    @Test func aDispositionOfNoneIsNotAbsent() throws {
        let error = try decoded(#"{"code":1,"message":"x","data":{"retryDisposition":"none"}}"#)
        #expect(error.retryDisposition != nil)
        #expect(error.retryDisposition == RetryDisposition.noneValue)
    }

    /// Go leaves empty members out, so an empty member and an absent one both
    /// read as absent.
    @Test func absentAndEmptyMembersReadAsAbsent() throws {
        for json in [
            #"{"code":1,"message":"x"}"#,
            #"{"code":1,"message":"x","data":null}"#,
            #"{"code":1,"message":"x","data":{"evenerErrorInfo":"","clientMutationId":"","mutationOutcome":"","retryDisposition":""}}"#,
        ] {
            let error = try decoded(json)
            #expect(error.evenerErrorInfo == nil)
            #expect(error.clientMutationId == nil)
            #expect(error.mutationOutcome == nil)
            #expect(error.retryDisposition == nil)
        }
        #expect(try decoded(#"{"code":1,"message":"x"}"#).errorData == nil)
    }

    @Test func dataThatIsNoErrorDataObjectHasNone() throws {
        #expect(try decoded(#"{"code":1,"message":"x","data":"text"}"#).errorData == nil)
        #expect(try decoded(#"{"code":1,"message":"x","data":{"mutationOutcome":5}}"#).errorData == nil)
    }

    @Test func anErrorBuiltInCodeReadsItsDataTheSameWay() throws {
        let data = try JSONDecoder().decode(
            JSONValue.self, from: Data(#"{"evenerErrorInfo":"upgradeRequired","retryDisposition":"blocked"}"#.utf8))
        let error = WireCallError(code: JSONRPCErrorCode.invalidRequest, message: "", data: data)
        #expect(error.errorData?.evenerErrorInfo == .upgradeRequired)
        #expect(error.retryDisposition == .blocked)
        #expect(error == (try decoded(#"{"code":-32600,"message":"","data":{"evenerErrorInfo":"upgradeRequired","retryDisposition":"blocked"}}"#)))
    }
}
