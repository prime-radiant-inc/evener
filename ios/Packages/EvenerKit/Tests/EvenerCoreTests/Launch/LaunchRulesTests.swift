import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// The pure rules behind New session: where a host stands, why Start is
/// held, where a project goes when the host changes, access modes and folder
/// paths.
struct LaunchRulesTests {
    private func row(_ name: String = "paradise-park", attached: Bool = true, midAttach: Bool = false) -> HostRow {
        HostRow(name: name, attached: attached, midAttach: midAttach)
    }

    // MARK: Host reach

    @Test func theHubsOwnMachineIsLocalAndOtherHostsArePendingBeforeTheList() {
        #expect(HostReach(host: LaunchHost.local, rows: nil) == .local)
        #expect(HostReach(host: "paradise-park", rows: nil) == .pending)
    }

    @Test func otherHostsAreReadFromTheHubsList() {
        #expect(HostReach(host: "paradise-park", rows: [row()]) == .connected)
        #expect(HostReach(host: "paradise-park", rows: [row(attached: false)]) == .offline)
        #expect(HostReach(host: "paradise-park", rows: [row(attached: false, midAttach: true)]) == .offline)
        #expect(HostReach(host: "paradise-park", rows: []) == .missing)
    }

    // MARK: Start gate

    private let ready = StartGateInput(
        ready: true,
        busy: false,
        cwd: "/home/jesse/git/evener",
        hasFirstMessage: true,
        reach: .local,
        unconfirmedModel: nil,
        startMayRepeat: false
    )

    private func with(_ change: (inout StartGateInput) -> Void) -> StartGateInput {
        var input = ready
        change(&input)
        return input
    }

    @Test func nothingHoldsAFormThatCanStart() {
        #expect(startBlock(ready) == nil)
        #expect(startBlock(with { $0.reach = .connected }) == nil)
        #expect(startBlock(with { $0.reach = .pending }) == nil)
    }

    @Test func waitsQuietlyForTheConnectionAndForWorkInFlight() {
        #expect(startBlock(with { $0.ready = false }) == .waiting)
        #expect(startBlock(with { $0.busy = true }) == .waiting)
        #expect(StartBlock.waiting.field == nil)
    }

    @Test func neverStartsOnAnOfflineOrMissingHost() {
        #expect(startBlock(with { $0.reach = .offline }) == .hostOffline)
        #expect(startBlock(with { $0.reach = .missing }) == .hostMissing)
        #expect(StartBlock.hostOffline.field == .host)
        #expect(StartBlock.hostMissing.field == .host)
    }

    @Test func asksForAProject() {
        let block = startBlock(with { $0.cwd = "  " })
        #expect(block == .needsProject)
        #expect(block?.field == .project)
    }

    @Test func asksForAFirstMessageAfterTheProject() {
        #expect(startBlock(with { $0.hasFirstMessage = false }) == .needsPrompt)
        #expect(startBlock(with { $0.hasFirstMessage = false })?.field == .prompt)
        #expect(startBlock(with {
            $0.hasFirstMessage = false
            $0.cwd = ""
        }) == .needsProject)
    }

    @Test func blamesTheModelWhenTheHostCouldNotListIt() {
        let model = ModelDescriptor(provider: "lunaroute", model: "glm-5.3-vision")
        let block = startBlock(with { $0.unconfirmedModel = model })
        #expect(block == .modelUnconfirmed(model))
        #expect(block?.field == .model)
        // It comes after the host and the project.
        #expect(startBlock(with {
            $0.unconfirmedModel = model
            $0.cwd = ""
        }) == .needsProject)
    }

    @Test func holdsADraftWhoseLastStartMayHaveWorked() {
        let block = startBlock(with { $0.startMayRepeat = true })
        #expect(block == .mayRepeat)
        #expect(block?.field == nil)
    }

    @Test func holdsAConfinementAnInstalledHarnessCannotHonor() {
        let block = startBlock(with { $0.acpConfinement = .readOnly })
        #expect(block == .harnessConfinement(.readOnly))
        #expect(block?.field == .access)
        // It comes after everything the form itself can still fix.
        #expect(startBlock(with {
            $0.acpConfinement = .readOnly
            $0.cwd = ""
        }) == .needsProject)
    }

    // MARK: Changing host

    @Test func keepsAProjectTheNewHostHas() {
        #expect(HostMove.toHost(cwd: "/home/jesse/git/evener", projectExists: true, recentOnHost: ["/Users/jesse/git/docs"])
            == HostMove(cwd: "/home/jesse/git/evener", note: nil))
    }

    @Test func movesToTheHostsMostRecentProjectAndSaysSo() {
        #expect(HostMove.toHost(cwd: "/home/jesse/git/evener", projectExists: false, recentOnHost: ["/Users/jesse/git/docs"])
            == HostMove(cwd: "/Users/jesse/git/docs", note: .projectChanged(from: "evener", to: "docs")))
    }

    @Test func namesTwoFoldersOfOneNameByTheShortestEndsThatDiffer() {
        #expect(HostMove.toHost(cwd: "/src/work/evener", projectExists: false, recentOnHost: ["/src/oss/evener"]).note
            == .projectChanged(from: "work/evener", to: "oss/evener"))
        // Paths that differ only at their first folder are given whole.
        #expect(HostMove.toHost(cwd: "/home/jesse/git/evener", projectExists: false, recentOnHost: ["/Users/jesse/git/evener"]).note
            == .projectChanged(from: "/home/jesse/git/evener", to: "/Users/jesse/git/evener"))
        // One path the end of the other: both are given whole.
        #expect(HostMove.toHost(cwd: "/a/evener", projectExists: false, recentOnHost: ["/b/a/evener"]).note
            == .projectChanged(from: "/a/evener", to: "/b/a/evener"))
    }

    @Test func asksForAProjectWhenTheHostRemembersNone() {
        #expect(HostMove.toHost(cwd: "/home/jesse/git/evener", projectExists: false, recentOnHost: [])
            == HostMove(cwd: "", note: .projectMissing(project: "evener")))
    }

    @Test func fillsAnEmptyProjectFromTheHostsMostRecentQuietly() {
        #expect(HostMove.toHost(cwd: "", projectExists: false, recentOnHost: ["/Users/jesse/git/docs"])
            == HostMove(cwd: "/Users/jesse/git/docs", note: nil))
    }

    @Test func namesAProjectByItsFolder() {
        #expect(FolderPaths.projectName("/home/jesse/git/evener/") == "evener")
        #expect(FolderPaths.projectName("/") == "/")
    }

    // MARK: Access

    @Test func theAccessAStartRunsWith() {
        #expect(AccessMode.effective(chosen: .readOnly, hubDefault: "off") == .readOnly)
        #expect(AccessMode.effective(chosen: nil, hubDefault: "workspace-write") == .workspaceWrite)
        #expect(AccessMode.effective(chosen: nil, hubDefault: nil) == .off)
        // A mode this build does not know is kept as the hub named it.
        #expect(AccessMode.effective(chosen: AccessMode(rawValue: "sealed"), hubDefault: nil).rawValue == "sealed")
    }

    @Test func theFormOffersFourDistinctModes() {
        #expect(AccessMode.offered.count == 4)
        #expect(Set(AccessMode.offered).count == 4)
        #expect(AccessMode.offered.first == .off)
    }

    @Test func theAccessAFormCanNameIsTheChoiceOrTheHubsKnownDefault() {
        #expect(AccessMode.known(chosen: .restricted, hubDefaults: nil) == .restricted)
        #expect(AccessMode.known(chosen: nil, hubDefaults: LaunchConfigLayer(sandbox: "workspace-write")) == .workspaceWrite)
        #expect(AccessMode.known(chosen: nil, hubDefaults: LaunchConfigLayer()) == .off)
    }

    @Test func theAccessIsUnknownWhileTheHubsDefaultIs() {
        #expect(AccessMode.known(chosen: nil, hubDefaults: nil) == nil)
    }

    // MARK: Folder paths

    @Test func basenameIgnoresTrailingSlashes() {
        #expect(FolderPaths.basename("/a/b/c") == "c")
        #expect(FolderPaths.basename("/a/b/c/") == "c")
        #expect(FolderPaths.basename("c") == "c")
    }

    @Test func parentBottomsOutAtTheRoot() {
        #expect(FolderPaths.parent(of: "/a/b") == "/a")
        #expect(FolderPaths.parent(of: "/a/b/") == "/a")
        #expect(FolderPaths.parent(of: "/a") == "/")
        #expect(FolderPaths.parent(of: "/") == "/")
        #expect(FolderPaths.parent(of: "relative") == "/")
    }

    @Test func childrenPrefixListsTheDirectoryAndKeepsHomeEmpty() {
        #expect(FolderPaths.childrenPrefix("") == "")
        #expect(FolderPaths.childrenPrefix("/srv") == "/srv/")
        #expect(FolderPaths.childrenPrefix("/srv/") == "/srv/")
    }

    @Test func aListingHasNoParentAtTheRootOrAtHome() {
        #expect(FolderListing(dir: "").parent == nil)
        #expect(FolderListing(dir: "/").parent == nil)
        #expect(FolderListing(dir: "/home/jesse").parent == "/home")
    }
}
