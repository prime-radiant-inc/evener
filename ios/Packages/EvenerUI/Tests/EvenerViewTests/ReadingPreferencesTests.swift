import EvenerCore
import EvenerMarkdown
import SwiftUI
import Testing
@testable import EvenerDesign
@testable import EvenerUI

/// A system text size, and the size the app draws at for each of its own
/// text size choices, smallest first.
struct DrawnSizes {
    let system: DynamicTypeSize
    let drawn: [DynamicTypeSize]
}

private let drawnSizes: [DrawnSizes] = [
    DrawnSizes(system: .xSmall, drawn: [.xSmall, .xSmall, .xSmall, .xSmall, .small, .medium]),
    DrawnSizes(system: .small, drawn: [.xSmall, .xSmall, .xSmall, .small, .medium, .large]),
    DrawnSizes(system: .medium, drawn: [.xSmall, .xSmall, .small, .medium, .large, .xLarge]),
    DrawnSizes(system: .large, drawn: [.xSmall, .xSmall, .medium, .large, .xLarge, .xxLarge]),
    DrawnSizes(system: .xLarge, drawn: [.xSmall, .small, .large, .xLarge, .xxLarge, .xxxLarge]),
    DrawnSizes(system: .xxLarge, drawn: [.xSmall, .medium, .xLarge, .xxLarge, .xxxLarge, .accessibility1]),
    DrawnSizes(system: .xxxLarge, drawn: [.small, .large, .xxLarge, .xxxLarge, .accessibility1, .accessibility2]),
    DrawnSizes(system: .accessibility1, drawn: [
        .accessibility1, .accessibility1, .accessibility1, .accessibility1, .accessibility2, .accessibility3,
    ]),
    DrawnSizes(system: .accessibility2, drawn: [
        .accessibility2, .accessibility2, .accessibility2, .accessibility2, .accessibility3, .accessibility3,
    ]),
    DrawnSizes(system: .accessibility3, drawn: Array(repeating: .accessibility3, count: 6)),
    DrawnSizes(system: .accessibility4, drawn: Array(repeating: .accessibility3, count: 6)),
    DrawnSizes(system: .accessibility5, drawn: Array(repeating: .accessibility3, count: 6)),
]

/// The sizes text and code are drawn at follow the person's system size and
/// their choices in the app, and stop growing at accessibility size 3.
@MainActor
struct ReadingPreferencesTests {
    @Test func conversationAndTitlesUseTheSystemFaceAndCodeKeepsItsOwnSize() {
        var environment = EnvironmentValues()
        environment.dynamicTypeSize = .large
        let regular = environment.fontResolutionContext
        environment.dynamicTypeSize = .accessibility3
        let large = environment.fontResolutionContext
        for style in [TextStyle.prose, .aside, .message, .sectionTitle, .heading1, .largeTitle] {
            let face = style.font.resolve(in: regular)
            #expect(CTFontCopyFamilyName(face.ctFont) == CTFontCopyFamilyName(Font.body.resolve(in: regular).ctFont))
            #expect(style.font.resolve(in: large).pointSize > face.pointSize)
        }
        let code = TextStyle.code.font.resolve(in: regular)
        #expect(code.isMonospaced)
        #expect(TextStyle.code.font.resolve(in: large).pointSize > code.pointSize)
    }

    @Test func liveStatesShareTheActionColorButTerminalWarningsAndSuccessStayDistinct() throws {
        let caution = try #require(BoardState.warning.signal)
        let approval = try #require(BoardState.approval.signal)
        let output = TerminalOutput(parsing: "\u{1B}[33m!\u{1B}[32m+")
        let runs = AttributedString(terminalLines: output.lines).runs
        let warning = try #require(runs.first?.swiftUI.foregroundColor)
        let success = try #require(runs.last?.swiftUI.foregroundColor)
        for appearance in [UIUserInterfaceStyle.light, .dark] {
            for contrast in [UIAccessibilityContrast.normal, .high] {
                let traits = UITraitCollection {
                    $0.userInterfaceStyle = appearance
                    $0.accessibilityContrast = contrast
                }
                func resolve(_ color: Color) -> UIColor { UIColor(color).resolvedColor(with: traits) }
                #expect(resolve(Signal.needsYou.mark) == resolve(Theme.accent))
                #expect(resolve(Signal.working.mark) == resolve(Theme.accent))
                #expect(resolve(Signal.needsYou.ink) == resolve(Theme.accentInk))
                #expect(resolve(approval.ink) == resolve(Theme.accentInk))
                #expect(resolve(caution.ink) == resolve(warning))
                #expect(resolve(ContextGauge.Tone.attention.color) == resolve(Signal.warning.mark))
                #expect(resolve(warning) != resolve(approval.ink))
                #expect(resolve(success) != resolve(Signal.working.ink))
                #expect(resolve(warning) != resolve(success))
                #if DEBUG
                func ratio(_ foreground: Color, _ background: Color) -> Double {
                    let environment = EnvironmentValues()
                    return ContrastRow.ratio(
                        Color(uiColor: resolve(foreground)).resolve(in: environment),
                        Color(uiColor: resolve(background)).resolve(in: environment))
                }
                #expect(ratio(Theme.onAccent, Theme.accent) >= 4.5)
                #expect(ratio(Theme.onFill, Theme.accentFill) >= 4.5)
                #expect(ratio(Theme.ink, Theme.selection) >= 4.5)
                #expect(ratio(Theme.ink, Theme.accentTint) >= 4.5)
                #expect(ratio(Theme.accentInk, Theme.accentTint) >= 4.5)
                #expect(ratio(Theme.ink, Theme.wash) >= 4.5)
                #expect(ratio(Theme.accentInk, Theme.wash) >= 4.5)
                for signal in Signal.allCases {
                    #expect(ratio(signal.ink, signal.tint) >= 4.5)
                    #expect(ratio(signal.mark, Theme.paper) >= 3)
                }
                #endif
            }
        }
    }

    @Test(arguments: drawnSizes)
    func textFollowsTheSystemSizeAndTheChoiceUpToTheLargest(_ sizes: DrawnSizes) {
        let drawn = AppTextSize.allCases.map {
            ReadingPreferences.sizes(system: sizes.system, text: $0, code: .followText).text.category
        }
        #expect(drawn == sizes.drawn)
    }

    @Test(arguments: DynamicTypeSize.allCases)
    func codeThatFollowsTextIsDrawnAtItsSize(system: DynamicTypeSize) {
        for text in AppTextSize.allCases {
            let sizes = ReadingPreferences.sizes(system: system, text: text, code: .followText)
            #expect(sizes.code.category == sizes.text.category)
            #expect(sizes.code.scale == sizes.text.scale)
        }
    }

    @Test func codeIsSizedFromTheTextsChoice() {
        let drawn = AppCodeSize.allCases.map {
            ReadingPreferences.sizes(system: .large, text: .larger, code: $0).code.category
        }
        #expect(drawn == [.xSmall, .small, .large, .xLarge, .xxLarge, .xxxLarge])
    }

    @Test(arguments: DynamicTypeSize.allCases)
    func codeStopsGrowingAtTheLargestSize(system: DynamicTypeSize) {
        for text in AppTextSize.allCases {
            for code in AppCodeSize.allCases {
                let size = ReadingPreferences.sizes(system: system, text: text, code: code).code
                #expect(size.category <= .accessibility3)
            }
        }
    }

    /// Below extra small, the smallest category, text is scaled down.
    @Test func choicesUnderTheSmallestCategoryAreScaledDown() {
        func scales(_ system: DynamicTypeSize) -> [CGFloat] {
            AppTextSize.allCases.map { ReadingPreferences.sizes(system: system, text: $0, code: .followText).text.scale }
        }
        #expect(scales(.xSmall) == [0.80, 0.80, 0.90, 1, 1, 1])
        #expect(scales(.large) == [0.80, 1, 1, 1, 1, 1])
        #expect(scales(.accessibility5) == [1, 1, 1, 1, 1, 1])
    }
}
