#if DEBUG
import SwiftUI

/// Every part of EvenerDesign in one place, with invented content, for
/// judging the design in a simulator. Debug builds only.
///
/// It has the app's shape: a Board in the sidebar and a conversation in the
/// detail, so it also shows how the parts sit in a split view on iPhone Duo.
/// The Parts page lists each part on its own and measures the palette's
/// contrast. The reading pages show what an agent writes, as the app sets
/// it: a long reply, a diff, command output, a reply as it streams, and a
/// long transcript for judging how scrolling holds up.
public struct DesignGallery: View {
    /// What a window too narrow for two columns opens on.
    public enum Page: String, Sendable, CaseIterable {
        case board
        case conversation
        case parts
        case reading
        case diff
        case output
        case streaming
        case transcript
    }

    /// A section of the Parts page.
    public enum Part: String, Sendable, CaseIterable {
        case marks
        case pulse
        case caret
        case type
        case buttons
        case composer
        case cards
        case banner
        case chips
        case haptics
        case color
        case contrast
    }

    @State private var detail: Page
    @State private var compactColumn: NavigationSplitViewColumn
    private let part: Part

    /// - Parameters:
    ///   - page: What a narrow window opens on. A window wide enough for two
    ///     columns always shows the Board beside it.
    ///   - part: The section the Parts page opens on.
    public init(page: Page = .board, part: Part = .marks) {
        detail = page == .board ? .conversation : page
        compactColumn = page == .board ? .sidebar : .detail
        self.part = part
    }

    public var body: some View {
        NavigationSplitView(preferredCompactColumn: $compactColumn) {
            GalleryBoard(open: show)
        } detail: {
            switch detail {
            case .parts: GalleryParts(openingPart: part)
            case .board, .conversation: GalleryConversation()
            case .reading: GalleryReading()
            case .diff: GalleryDiff()
            case .output: GalleryOutput()
            case .streaming: GalleryStreaming()
            case .transcript: GalleryTranscript()
            }
        }
        .evenerTheme()
    }

    private func show(_ page: Page) {
        detail = page
        compactColumn = .detail
    }
}
#endif
