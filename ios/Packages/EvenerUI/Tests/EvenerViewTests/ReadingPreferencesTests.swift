import EvenerCore
import SwiftUI
import Testing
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
