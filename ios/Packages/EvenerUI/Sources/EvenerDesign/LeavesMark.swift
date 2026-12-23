import SwiftUI

/// The arrow at the trailing edge of a row that leaves Evener: for Safari or
/// another app.
public struct LeavesMark: View {
    public init() {}

    public var body: some View {
        Image(systemName: "arrow.up.right")
            .textStyle(.mark)
            .foregroundStyle(Theme.inkTertiary)
            .accessibilityHidden(true)
    }
}
