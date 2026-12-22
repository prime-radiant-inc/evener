import SwiftUI
@testable import EvenerUI

extension DynamicTypeSize {
    /// The largest size the app draws text at, for tests that draw a view at
    /// it without `ReadingPreferences` around the view.
    @MainActor static let largestDrawn = ReadingPreferences.largestSize
}
