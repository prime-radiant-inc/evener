import AppWireTypes
import Testing
@testable import EvenerUI

struct ProjectConfigFileTests {
    @Test func everyNamedMCPFileIsListedAndApprovedByItsOwnHash() {
        let resolved = LaunchConfigResolved(
            effective: LaunchConfigLayer(), layers: [:], provenance: [:],
            mcp: status("/repo/.evener/mcp.json", hash: "own"),
            namedMcp: [status("/repo/tools/first.json", hash: "first"), status("/elsewhere/second.json", hash: "second")])

        let files = ProjectConfigFile.present(in: resolved)

        #expect(files.map(\.status.hash) == ["own", "first", "second"])
        #expect(files.allSatisfy { $0.name == "mcp.json" })
        #expect(Set(files.map(\.id)).count == 3)
        #expect(files.map { $0.title(in: "/repo") } == [".evener/mcp.json", "tools/first.json", "/elsewhere/second.json"])
    }

    @Test func unreadableFilesRemainVisibleWithoutTrustApprovalAndAbsentFilesAreHidden() {
        let resolved = LaunchConfigResolved(
            effective: LaunchConfigLayer(), layers: [:], provenance: [:],
            repo: RepoLaunchConfigStatus(path: "/repo/.evener/launch.toml", hash: "", trust: "absent", preview: ""),
            local: RepoLaunchConfigStatus(path: "/repo/.evener/launch.local.toml", hash: "", trust: "untrusted", preview: "sandbox = ["),
            mcp: status("/repo/.evener/mcp.json", hash: "mcp-hash"),
            namedMcp: [RepoLaunchConfigStatus(path: "/repo/tools/trusted.json", hash: "trusted-hash", trust: "trusted", preview: "{}")])

        let files = ProjectConfigFile.present(in: resolved)

        #expect(files.map { $0.title(in: "/repo") } == [".evener/launch.local.toml", ".evener/mcp.json", "tools/trusted.json"])
        #expect(files.map(\.isReadable) == [false, true, true])
        #expect(files.map(\.canTrust) == [false, true, false])
    }

    private func status(_ path: String, hash: String) -> RepoLaunchConfigStatus {
        RepoLaunchConfigStatus(path: path, hash: hash, trust: "untrusted", preview: "{}")
    }
}
