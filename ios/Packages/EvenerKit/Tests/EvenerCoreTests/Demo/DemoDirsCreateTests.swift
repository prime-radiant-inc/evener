import AppWire
import AppWireTypes
import EvenerCore
import Foundation
import Testing

/// The demo makes folders the way the hub's `evener/dirs/create` does
/// (cmd/evener-hub/app_dirs.go): `~/` is the home folder, and a folder the
/// demo's person cannot write fails as the filesystem would.
@Suite(.timeLimit(.minutes(1)))
struct DemoDirsCreateTests {
    @Test func aFolderUnderTheHomeFolderIsMadeAtItsAbsolutePath() async throws {
        let h = try await DemoHarness()
        let made = try await h.client.call(.evenerDirsCreate, DirsCreateParams(path: "~/mintleaf"))
        #expect(made.path == "/Users/demo/mintleaf")
        #expect(made.created)

        let listed = try await h.client.call(.evenerPathsComplete, PathsCompleteParams(prefix: "/Users/demo/min"))
        #expect(listed.data.contains("/Users/demo/mintleaf"))

        let again = try await h.client.call(.evenerDirsCreate, DirsCreateParams(path: "/Users/demo/mintleaf/"))
        #expect(again.path == "/Users/demo/mintleaf")
        #expect(!again.created)
    }

    @Test func aFolderOutsideTheHomeFolderFailsAsTheFilesystemRefusesIt() async throws {
        let h = try await DemoHarness()
        do {
            _ = try await h.client.call(.evenerDirsCreate, DirsCreateParams(path: "/mintleaf"))
            Issue.record("the demo made a folder its person cannot write")
        } catch let error as WireCallError {
            #expect(error.code == JSONRPCErrorCode.internalError)
            #expect(error.errorData?.evenerErrorInfo == .internal)
        }
        let listed = try await h.client.call(.evenerPathsComplete, PathsCompleteParams(prefix: "/min"))
        #expect(listed.data.isEmpty)
    }
}
