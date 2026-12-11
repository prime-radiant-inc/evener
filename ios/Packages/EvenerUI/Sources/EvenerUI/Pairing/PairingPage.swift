import EvenerCore
import EvenerDesign
import SwiftUI

/// The shape every pairing screen shares: something to read, the one thing
/// to do, and the quieter things to do instead.
///
/// In a narrow window the reading stands at the top and the actions at the
/// bottom. In a wide one they stand side by side. Where the device is folded,
/// the reading takes the part before the fold and the actions the part after
/// it, so nothing lies across the fold.
struct PairingPage<Reading: View, Primary: View, Secondary: View>: View {
    private let reading: Reading
    private let primary: Primary
    private let secondary: Secondary

    init(
        @ViewBuilder reading: () -> Reading,
        @ViewBuilder primary: () -> Primary,
        @ViewBuilder secondary: () -> Secondary
    ) {
        self.reading = reading()
        self.primary = primary()
        self.secondary = secondary()
    }

    var body: some View {
        GeometryReader { proxy in
            // The system reports each fold as a division, in this view's own
            // space: active where the device is folded now, inactive where
            // it lies flat.
            let arrangement = PairingPageArrangement(
                size: proxy.size,
                folds: proxy.reservedRegions(kind: .division).map(\.frame),
                creases: proxy.reservedRegions(kind: .division, options: .includeInactive).map(\.frame))
            switch arrangement {
            case .stacked:
                StackedPage(reading: reading, primary: primary, secondary: secondary)
            case .columns(let first, let gap):
                HStack(alignment: .center, spacing: gap) {
                    ReadingPane(reading: reading)
                        .frame(width: first)
                    ActionsPane(primary: primary, secondary: secondary)
                        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .center)
                }
            case .rows(let first, let gap):
                VStack(spacing: gap) {
                    ReadingPane(reading: reading)
                        .frame(height: first)
                    ActionsPane(primary: primary, secondary: secondary)
                        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
                }
            }
        }
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
    }
}

// MARK: Narrow windows

/// One column. When everything fits, nothing scrolls and the actions rest at
/// the bottom. When it does not, as at the largest text sizes, the reading
/// and the quieter actions scroll while the primary action stays in a bar,
/// always within reach.
private struct StackedPage<Reading: View, Primary: View, Secondary: View>: View {
    let reading: Reading
    let primary: Primary
    let secondary: Secondary

    /// The widest a single column reads comfortably.
    private static var readableWidth: CGFloat { 520 }

    var body: some View {
        ViewThatFits(in: .vertical) {
            VStack(alignment: .leading, spacing: 0) {
                reading
                    .frame(maxWidth: .infinity, alignment: .leading)
                Spacer(minLength: 32)
                VStack(spacing: 12) {
                    primary
                    secondary
                }
            }
            .padding(.horizontal, PagePadding.horizontal)
            .padding(.top, PagePadding.top)
            .padding(.bottom, PagePadding.bottom)
            .frame(maxWidth: Self.readableWidth)
            .frame(maxWidth: .infinity)

            ScrollView {
                VStack(alignment: .leading, spacing: 32) {
                    reading
                        .frame(maxWidth: .infinity, alignment: .leading)
                    secondary
                }
                .padding(.horizontal, PagePadding.horizontal)
                .padding(.top, PagePadding.top)
                .padding(.bottom, PagePadding.bottom)
                .frame(maxWidth: Self.readableWidth)
                .frame(maxWidth: .infinity)
            }
            // The bar is as wide as the reading and starts at the same edge.
            // Beside iPhone Duo's vertical bar the system offers a bottom bar
            // more room than the content has, and centering in that room
            // would set the action off the reading's column.
            .safeAreaBar(edge: .bottom, alignment: .leading) {
                primary
                    .accessibilityShowsLargeContentViewer()
                    .padding(.horizontal, PagePadding.horizontal)
                    .padding(.vertical, 12)
                    .frame(maxWidth: Self.readableWidth)
                    .frame(maxWidth: .infinity)
            }
        }
    }
}

// MARK: Divided windows

private struct ReadingPane<Reading: View>: View {
    let reading: Reading

    var body: some View {
        ViewThatFits(in: .vertical) {
            padded
            ScrollView { padded }
        }
    }

    private var padded: some View {
        reading
            .padding(.horizontal, PagePadding.horizontal)
            .padding(.vertical, PagePadding.top)
            .frame(maxWidth: .infinity, alignment: .leading)
    }
}

private struct ActionsPane<Primary: View, Secondary: View>: View {
    let primary: Primary
    let secondary: Secondary

    /// Buttons wider than this stop reading as buttons.
    private static var widestActions: CGFloat { 380 }

    var body: some View {
        ViewThatFits(in: .vertical) {
            actions
            ScrollView { actions }
        }
    }

    private var actions: some View {
        VStack(spacing: 12) {
            primary
            secondary
        }
        .frame(maxWidth: Self.widestActions)
        .padding(.horizontal, PagePadding.horizontal)
        .padding(.vertical, PagePadding.top)
        .frame(maxWidth: .infinity)
    }
}

private enum PagePadding {
    static let horizontal: CGFloat = 24
    static let top: CGFloat = 28
    static let bottom: CGFloat = 16
}
