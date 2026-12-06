import CoreGraphics
import Testing
@testable import EvenerCore

/// Window sizes are the ones measured for the design
/// (docs/superpowers/specs/2026-12-01-evener-ios-native-design.md, "iPhone
/// Duo"), less the 84 point bar where the system shows one.
@Suite struct PairingPageArrangementTests {
    private let slab = CGSize(width: 402, height: 874)
    private let duoCover = CGSize(width: 382, height: 644)
    private let duoOpen = CGSize(width: 867, height: 669)
    private let duoRotated = CGSize(width: 669, height: 951)
    /// The fold of an open Duo, as a band down the window.
    private let uprightFold = CGRect(x: 455, y: 0, width: 40, height: 669)
    /// The fold of a rotated Duo, as a band across the window.
    private let levelFold = CGRect(x: 0, y: 455, width: 669, height: 40)

    @Test func aNarrowWindowIsOneColumn() {
        #expect(PairingPageArrangement(size: slab, folds: [], creases: []) == .stacked)
        #expect(PairingPageArrangement(size: duoCover, folds: [], creases: []) == .stacked)
    }

    @Test func aWideWindowWithoutACreaseIsHalvedAroundAGutter() {
        let landscape = CGSize(width: 874, height: 402)
        guard case .columns(let first, let gap) = PairingPageArrangement(size: landscape, folds: [], creases: []) else {
            Issue.record("expected columns")
            return
        }
        #expect(gap > 0)
        // The two columns are equal.
        #expect(first == landscape.width - first - gap)
    }

    @Test func aWindowJustTooNarrowForTwoColumnsStaysOne() {
        #expect(PairingPageArrangement(size: duoRotated, folds: [], creases: []) == .stacked)
    }

    @Test func aFoldedWindowPartsItsColumnsAtTheFold() {
        #expect(PairingPageArrangement(size: duoOpen, folds: [uprightFold], creases: [uprightFold])
            == .columns(first: 455, gap: 40))
    }

    @Test func aFlatWindowPartsItsColumnsAtTheCreaseSoFoldingMovesNothing() {
        let flat = PairingPageArrangement(size: duoOpen, folds: [], creases: [uprightFold])
        let folded = PairingPageArrangement(size: duoOpen, folds: [uprightFold], creases: [uprightFold])
        #expect(flat == folded)
    }

    @Test func aCreaseDrawnAsALineStillLeavesAGutter() {
        let line = CGRect(x: 475, y: 0, width: 0, height: 669)
        guard case .columns(let first, let gap) = PairingPageArrangement(size: duoOpen, folds: [], creases: [line]) else {
            Issue.record("expected columns")
            return
        }
        #expect(first == 475)
        #expect(gap > 0)
    }

    @Test func aWindowFoldedLikeALaptopPutsReadingAboveTheFoldAndActionsBelow() {
        #expect(PairingPageArrangement(size: duoRotated, folds: [levelFold], creases: [levelFold])
            == .rows(first: 455, gap: 40))
    }

    @Test func aRotatedWindowLyingFlatIsOneColumn() {
        // Its crease runs across, and nothing is gained by breaking a flat
        // column in two.
        #expect(PairingPageArrangement(size: duoRotated, folds: [], creases: [levelFold]) == .stacked)
    }

    @Test func aFoldTooNearAnEdgeDoesNotDivideTheWindow() {
        // A sheet that reaches only a little past the fold.
        let sheet = CGSize(width: 520, height: 600)
        let nearEdge = CGRect(x: 60, y: 0, width: 40, height: 600)
        #expect(PairingPageArrangement(size: sheet, folds: [nearEdge], creases: [nearEdge]) == .stacked)
        let nearBottom = CGRect(x: 0, y: 500, width: 520, height: 40)
        #expect(PairingPageArrangement(size: sheet, folds: [nearBottom], creases: [nearBottom]) == .stacked)
    }

    @Test func aFoldOutsideTheWindowIsIgnored() {
        let elsewhere = CGRect(x: 900, y: 0, width: 40, height: 669)
        #expect(PairingPageArrangement(size: slab, folds: [elsewhere], creases: [elsewhere]) == .stacked)
        let before = CGRect(x: -200, y: 0, width: 40, height: 669)
        guard case .columns(let first, let gap) = PairingPageArrangement(size: duoOpen, folds: [before], creases: [before]) else {
            Issue.record("expected columns")
            return
        }
        // Halved as a window with no crease is.
        #expect(first == duoOpen.width - first - gap)
    }
}
