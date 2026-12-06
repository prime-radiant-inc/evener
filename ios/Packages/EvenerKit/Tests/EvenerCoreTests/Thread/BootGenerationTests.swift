import Testing
@testable import EvenerCore

/// Translated from appwire-client/typescript/bootGeneration.test.ts, whose
/// table mirrors appwire/boot_generation_test.go row for row.
struct BootGenerationTests {
    static let cases: [(String, String, BootGenerationAction)] = [
        ("3", "3", .apply),
        (BootGeneration.daemonless, BootGeneration.daemonless, .apply),
        ("3", "2", .ignore),
        ("10", "9", .ignore),
        ("3", "4", .replace),
        // Numeric, not lexical: 10 is higher than 9.
        ("9", "10", .replace),
        ("3", BootGeneration.daemonless, .replace),
        (BootGeneration.daemonless, "1", .replace),
        // Nothing held yet: whatever arrives replaces.
        ("", "1", .replace),
        ("", BootGeneration.daemonless, .replace),
        // A descendant's token, qualified by its root.
        ("3@root1", "3@root1", .apply),
        ("3@root1", "2@root1", .ignore),
        ("3@root1", "4@root1", .replace),
        ("9@root1", "10@root1", .replace),
        // Different owners never compare.
        ("3@root1", "2@root2", .replace),
        ("3@root1", "4@root2", .replace),
        // Qualified against unqualified, either way, replaces.
        ("3@root1", "2", .replace),
        ("3", "2@root1", .replace),
        ("3", "4@root1", .replace),
        ("3@root1", BootGeneration.daemonless, .replace),
        (BootGeneration.daemonless, "1@root1", .replace),
        // unknown-owner applies only to itself.
        (BootGeneration.unknownOwner, BootGeneration.unknownOwner, .apply),
        ("3", BootGeneration.unknownOwner, .replace),
        (BootGeneration.unknownOwner, "3", .replace),
        (BootGeneration.unknownOwner, "2", .replace),
        (BootGeneration.daemonless, BootGeneration.unknownOwner, .replace),
        (BootGeneration.unknownOwner, "3@root1", .replace),
        // A malformed token is some other token: it replaces.
        ("3@", "2@", .replace),
        ("3", "x", .replace),
    ]

    @Test(arguments: cases)
    func compares(held: String, incoming: String, expected: BootGenerationAction) {
        #expect(BootGeneration.compare(held: held, incoming: incoming) == expected)
    }

    @Test func countersBeyondDoublePrecisionCompareExactly() {
        #expect(BootGeneration.compare(held: "9007199254740993", incoming: "9007199254740992") == .ignore)
        #expect(BootGeneration.compare(held: "9007199254740992", incoming: "9007199254740993") == .replace)
    }

    @Test func anOmittedTokenComparesAsNothingHeld() {
        #expect(BootGeneration.compare(held: nil, incoming: "1") == .replace)
        #expect(BootGeneration.compare(held: "1", incoming: nil) == .replace)
        #expect(BootGeneration.compare(held: nil, incoming: BootGeneration.daemonless) == .replace)
        #expect(BootGeneration.compare(held: nil, incoming: nil) == .apply)
        #expect(BootGeneration.compare(held: "", incoming: nil) == .apply)
    }

    @Test func onlyATokenThatNamesAGenerationIsAdoptable() {
        #expect(BootGeneration.adoptable("4") == "4")
        #expect(BootGeneration.adoptable("4@root1") == "4@root1")
        #expect(BootGeneration.adoptable(BootGeneration.daemonless) == BootGeneration.daemonless)
        #expect(BootGeneration.adoptable(BootGeneration.unknownOwner) == nil)
        #expect(BootGeneration.adoptable(nil) == nil)
        #expect(BootGeneration.adoptable("") == nil)
    }

    @Test func onlyAProvablyOlderSampleIsRetired() {
        #expect(BootGeneration.retires(adopted: "4", candidate: "3"))
        #expect(BootGeneration.retires(adopted: "10", candidate: "9"))
        #expect(BootGeneration.retires(adopted: "4@root1", candidate: "3@root1"))
        #expect(!BootGeneration.retires(adopted: "4", candidate: "4"))
        #expect(!BootGeneration.retires(adopted: "4", candidate: "5"))
        #expect(!BootGeneration.retires(adopted: "4", candidate: "3@root1"))
        #expect(!BootGeneration.retires(adopted: "4@root1", candidate: "3@root2"))
        #expect(!BootGeneration.retires(adopted: "4", candidate: BootGeneration.daemonless))
        #expect(!BootGeneration.retires(adopted: BootGeneration.daemonless, candidate: "4"))
        #expect(!BootGeneration.retires(adopted: "4", candidate: BootGeneration.unknownOwner))
        #expect(!BootGeneration.retires(adopted: "4", candidate: nil))
        #expect(!BootGeneration.retires(adopted: "4", candidate: ""))
        #expect(!BootGeneration.retires(adopted: nil, candidate: "3"))
    }

    @Test func aSuccessfulReadAdoptsALiveGenerationButNeverDaemonless() {
        #expect(BootGeneration.live("4") == "4")
        #expect(BootGeneration.live("4@root1") == "4@root1")
        #expect(BootGeneration.live(BootGeneration.daemonless) == nil)
        #expect(BootGeneration.live(BootGeneration.unknownOwner) == nil)
        #expect(BootGeneration.live(nil) == nil)
        #expect(BootGeneration.live("") == nil)
    }
}
