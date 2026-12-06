import SwiftUI

/// A native settings or editing form with raised rows on the page.
public struct PaperForm<Content: View>: View {
    private let rows: Content

    public init(@ViewBuilder content: () -> Content) {
        rows = content()
    }

    public var body: some View {
        Form {
            rows.listRowBackground(Theme.raised)
        }
        .modifier(PaperCollectionSurface())
    }
}

public enum PaperListStyle {
    case grouped
    case flat
}

/// Settings and pickers group raised rows. Reading and inspection keep the
/// rows flat on the same paper as the rest of the page.
public struct PaperList<Content: View>: View {
    private let style: PaperListStyle
    private let rows: Content

    public init(_ style: PaperListStyle = .grouped, @ViewBuilder content: () -> Content) {
        self.style = style
        rows = content()
    }

    public var body: some View {
        let list = List {
            rows.listRowBackground(style == .flat ? Theme.paper : Theme.raised)
        }
        .modifier(PaperCollectionSurface())
        switch style {
        case .grouped: list.listStyle(.insetGrouped)
        case .flat: list.listStyle(.plain)
        }
    }
}

private struct PaperCollectionSurface: ViewModifier {
    @Environment(\.comfortableSpacing) private var comfortable

    func body(content: Content) -> some View {
        content
            .environment(\.defaultMinListRowHeight, comfortable ? 50 : Metrics.minimumTarget)
            .scrollContentBackground(.hidden)
            .background(Theme.paper, ignoresSafeAreaEdges: .all)
    }
}
