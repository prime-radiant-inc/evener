import AppWireTypes
import EvenerDesign
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// Title, activity or preview, then project, remote host and age. Larger text
/// can wrap where a single phone line would fit only a few words.
@MainActor
struct BoardRowLineTests {
    /// A phone's width, edge to edge, as a row is given it.
    private static let width: CGFloat = 402

    @Test func aLongHubNameTakesOneLineBesideTheOrderMenu() throws {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.steadyBands)
        defer { app.leaveDemo() }
        let hub = try #require(app.hub)
        for size in [DynamicTypeSize.large, .xxxLarge, .largestDrawn] {
            for width: CGFloat in [296, Self.width] {
                func height(_ name: String) -> CGFloat {
                    let content = BoardMasthead(hub: hub, name: name)
                        .frame(width: width).environment(app).environment(\.dynamicTypeSize, size)
                    return UIHostingController(rootView: content)
                        .sizeThatFits(in: CGSize(width: width, height: .greatestFiniteMagnitude)).height
                }
                let short = height("sfo")
                #expect(short >= Metrics.minimumTarget)
                #expect(height("sfo.workspace.california.example.org") <= short + 1)
            }
        }
    }

    @Test func filterTotalsStayLowerBoundsUntilTheirOwnPagesArrive() throws {
        func index(live: Bool = false, needsYou: Bool = false) -> BoardIndex {
            BoardIndex(needsYou: 50, bands: BoardBands(), recent: 2, hasMoreLiveSessions: live,
                       hasMoreNeedsYou: needsYou, selection: .constant(nil))
        }
        let live = index(live: true)
        let decisions = index(needsYou: true)
        #expect(live.total(in: nil) == 52)
        #expect(live.total(in: .needsYou) == 50)
        #expect(live.total(in: .idle) == 0)
        for spoken in [false, true] {
            func rendered(_ index: BoardIndex, _ band: BoardBand?) throws -> Data {
                let image = try drawnPicture(of: index.count(50, in: band, spoken: spoken))
                return try #require(image.pngData())
            }
            let exact = try rendered(index(), nil)
            let partial = try rendered(live, .working)
            #expect(exact != partial)
            #expect(try rendered(live, nil) == partial)
            #expect(try rendered(live, .needsYou) == exact)
            #expect(try rendered(decisions, nil) == partial)
            #expect(try rendered(decisions, .needsYou) == partial)
            #expect(try rendered(decisions, .working) == exact)
        }
    }

    private func row(state: String, _ edit: (inout NavigationSessionSummary) -> Void = { _ in }) -> BoardRow {
        var summary = NavigationSessionSummary(
            ref: "local:row", hostId: "local", sessionId: "row", title: "Title", project: "", state: state,
            kind: "session")
        edit(&summary)
        return BoardClassifier().row(summary)
    }

    private func height(_ row: BoardRow, size: DynamicTypeSize) -> CGFloat {
        let content = BoardSessionRowLabel(row: row, isNested: false)
            .frame(width: Self.width, alignment: .leading)
            .environment(\.dynamicTypeSize, size)
        return UIHostingController(rootView: content)
            .sizeThatFits(in: CGSize(width: Self.width, height: .greatestFiniteMagnitude)).height
    }

    /// More than two lines at every size, within the 200 characters the hub
    /// sends at most.
    private static let long = Array(repeating: "word", count: 40).joined(separator: " ")
    private static let twoLines = "word\nword"

    @Test(arguments: [false, true])
    func whatASessionIsDoingTakesOneLine(atTheLargestSize: Bool) {
        let size: DynamicTypeSize = atTheLargestSize ? .largestDrawn : .large
        func working(_ intent: String) -> BoardRow { row(state: "active") { $0.runningJobIntent = intent } }
        #expect(height(working(Self.long), size: size) == height(working("word"), size: size))
    }

    @Test func aPreviewTakesOneLineOnAPhoneAndTwoAtTheLargestSize() {
        func idle(_ message: String) -> BoardRow { row(state: "idle") { $0.lastMessage = message } }
        #expect(height(idle(Self.long), size: .large) == height(idle("word"), size: .large))
        let two = height(idle(Self.twoLines), size: .largestDrawn)
        #expect(two > height(idle("word"), size: .largestDrawn))
        #expect(height(idle(Self.long), size: .largestDrawn) == two)
    }

    @Test func aTitleTakesOneLineOnAPhoneAndTwoAtTheLargestSize() {
        func titled(_ title: String) -> BoardRow { row(state: "idle") { $0.title = title } }
        #expect(height(titled(Self.long), size: .large) == height(titled("word"), size: .large))
        let two = height(titled(Self.twoLines), size: .largestDrawn)
        #expect(two > height(titled("word"), size: .largestDrawn))
        #expect(height(titled(Self.long), size: .largestDrawn) == two)
    }

    @Test func aRemoteHostAndAnActiveSessionsAgeShareTheProjectLine() {
        let now = Date.now.ISO8601Format()
        let bare = row(state: "active")
        let dated = row(state: "active") { $0.updatedAt = now }
        let remote = row(state: "active") { $0.hostId = "remote" }
        let all = row(state: "active") {
            $0.project = "ab"
            $0.hostId = "remote"
            $0.updatedAt = now
        }
        let withMetadata = height(all, size: .large)
        #expect(withMetadata > height(bare, size: .large))
        #expect(height(remote, size: .large) == withMetadata)
        #expect(height(dated, size: .large) == withMetadata)
    }

    @Test func searchAndTheBoardDateAWorkingSessionFromItsLatestUpdate() throws {
        let session = row(state: "active") {
            $0.turnEndedAt = "2026-12-01T12:00:00Z"
            $0.updatedAt = "2026-12-01T12:30:00Z"
        }
        let updated = try #require(session.updatedAt)
        #expect(session.activityDate == updated)
        let age = BoardSearchAge(result: SearchResult(ref: session.ref), boardRow: session, isLive: true)
        guard case .since(let date) = age else {
            Issue.record("The live search result omitted the session's age")
            return
        }
        #expect(date == updated)
    }

    @Test func atTheLargestSizeTheAgeSharesTheProjectsLine() {
        let undated = row(state: "idle") { $0.project = "ab" }
        let dated = row(state: "idle") {
            $0.project = "ab"
            $0.updatedAt = Date.now.addingTimeInterval(-120).ISO8601Format()
        }
        #expect(height(dated, size: .largestDrawn) == height(undated, size: .largestDrawn))
    }

    @Test func aManagersScopeShowsInItsRowAndSpokenLabel() throws {
        func session(manager: Bool, projectManager: Bool) -> BoardRow {
            row(state: "idle") {
                $0.manager = manager
                $0.projectManager = projectManager
            }
        }
        func rendered(_ row: BoardRow) throws -> Data {
            let label = BoardSessionRowLabel(row: row, isNested: false)
                .frame(width: Self.width, alignment: .leading)
            return try #require(try drawnPicture(of: label).pngData())
        }
        func spoken(_ row: BoardRow) throws -> Data {
            try #require(try drawnPicture(of: row.spokenLabel(
                now: .now, includeProject: false, remoteHost: nil)).pngData())
        }

        let ordinary = session(manager: false, projectManager: false)
        let global = session(manager: true, projectManager: false)
        let project = session(manager: true, projectManager: true)
        let plain = try rendered(ordinary)
        let globalRow = try rendered(global)
        let projectRow = try rendered(project)
        #expect(globalRow != plain)
        #expect(projectRow != globalRow)
        #expect(projectRow != plain)
        #expect(try spoken(ordinary) != spoken(global))
        #expect(try spoken(global) != spoken(project))
    }
}
