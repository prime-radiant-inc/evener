import EvenerCore
import EvenerDesign
import Observation
import SwiftUI
import UIKit

// The images of a transcript: read through the session's own loader, which
// sends the hub's token to the hub and to nowhere else, shown small in the
// transcript, and opened to the full screen.

/// One image's bytes on their way to the screen.
@MainActor
@Observable
final class TranscriptImageLoad {
    enum Phase {
        case loading
        case loaded(thumbnail: UIImage)
        /// The image cannot be had: it names nothing, the hub refused it, or
        /// it is larger than the app reads. Trying again would change nothing.
        case unavailable
    }

    private(set) var phase = Phase.loading
    /// The image as it was sent, for the full screen.
    @ObservationIgnored private(set) var data: Data?

    @ObservationIgnored private let image: ItemImage
    @ObservationIgnored private var running = false

    /// The longest side of the picture a transcript shows, in pixels: enough
    /// for the largest thumbnail on a 3x screen.
    private static let thumbnailSide: CGFloat = 900

    init(image: ItemImage) {
        self.image = image
    }

    /// Reads the image until it is on screen or cannot be had. A hub out of
    /// reach is tried again, a little later each time, for as long as the
    /// caller's task lives; nothing asks the person to.
    func run(reading read: (ItemImage) async throws -> Data) async {
        guard !running, case .loading = phase else { return }
        running = true
        defer { running = false }
        var failures = 0
        while !Task.isCancelled {
            do {
                let data = try await read(image)
                guard let full = UIImage(data: data) else {
                    phase = .unavailable
                    return
                }
                let side = max(full.size.width, full.size.height) * full.scale
                let scale = min(1, Self.thumbnailSide / max(side, 1))
                let size = CGSize(width: full.size.width * scale, height: full.size.height * scale)
                let thumbnail = await full.byPreparingThumbnail(ofSize: size) ?? full
                self.data = data
                phase = .loaded(thumbnail: thumbnail)
                return
            } catch TranscriptImageError.unreachable {
                failures += 1
                try? await Task.sleep(for: RetryBackoff.delay(afterFailures: failures))
            } catch {
                phase = .unavailable
                return
            }
        }
    }
}

/// The image loads of one conversation, one for each image, so an image
/// scrolled away and back is not read again.
@MainActor
final class TranscriptImageShelf {
    private var loads: [String: TranscriptImageLoad] = [:]

    func load(for image: ItemImage) -> TranscriptImageLoad {
        if let load = loads[image.src] { return load }
        let load = TranscriptImageLoad(image: image)
        loads[image.src] = load
        return load
    }
}

/// Sent attachments share a strip; a tool's returned images fit the reading column.
struct ImageStrip: View {
    let images: [AttachmentImage]
    let fromSender: Bool
    let shelf: TranscriptImageShelf
    let read: (ItemImage) async throws -> Data
    let open: (AttachmentImage) -> Void

    // One image is shown large enough to read; several share a row.
    @ScaledMetric(relativeTo: .body) private var single: CGFloat = 200
    @ScaledMetric(relativeTo: .body) private var several: CGFloat = 120

    var body: some View {
        let height = images.count == 1 ? single : several
        if fromSender {
            ScrollView(.horizontal) {
                HStack(spacing: 8) {
                    ForEach(images) { image in
                        Thumbnail(image: image, load: shelf.load(for: image.image), height: height, read: read, open: open)
                    }
                }
            }
            .scrollIndicators(.hidden)
            .scrollBounceBehavior(.basedOnSize, axes: .horizontal)
        } else {
            let size: GridItem.Size = images.count == 1 ? .flexible() : .adaptive(minimum: min(height, 140))
            LazyVGrid(columns: [GridItem(size, alignment: .leading)], alignment: .leading, spacing: 8) {
                ForEach(images) { image in
                    Thumbnail(image: image, load: shelf.load(for: image.image), height: height, fitsColumn: true, read: read, open: open)
                }
            }
        }
    }
}

private struct Thumbnail: View {
    let image: AttachmentImage
    let load: TranscriptImageLoad
    let height: CGFloat
    var fitsColumn = false
    let read: (ItemImage) async throws -> Data
    let open: (AttachmentImage) -> Void

    var body: some View {
        let shape = RoundedRectangle(cornerRadius: 12, style: .continuous)
        Group {
            switch load.phase {
            case .loaded(let thumbnail):
                Button {
                    open(image)
                } label: {
                    Image(uiImage: thumbnail)
                        .resizable()
                        .aspectRatio(thumbnail.size, contentMode: .fit)
                        .frame(minHeight: fitsColumn ? nil : height, idealHeight: height, maxHeight: height)
                        .clipShape(shape)
                        .overlay { shape.strokeBorder(Theme.hairline, lineWidth: 1) }
                        .contentShape(shape)
                }
                .buttonStyle(.plain)
                .accessibilityLabel(label)
                .accessibilityHint(Text("Opens the image", comment: "VoiceOver hint on an image in the transcript."))
                .accessibilityAddTraits(.isImage)
                .accessibilityIdentifier("transcript.image")
            case .loading:
                // The image's place, quiet until the image fills it.
                shape
                    .fill(Theme.inset)
                    .frame(width: fitsColumn ? nil : height * 4 / 3, height: height)
                    .accessibilityLabel(label)
                    .accessibilityValue(Text("Loading", comment: "VoiceOver value of an image that is still being read."))
            case .unavailable:
                VStack(alignment: .leading, spacing: 6) {
                    Image(systemName: "photo")
                        .font(.system(.title3, design: .default, weight: .regular))
                        .accessibilityHidden(true)
                    Text("Image unavailable", comment: "In place of a transcript image that cannot be read.")
                        .textStyle(.caption)
                        .multilineTextAlignment(.leading)
                }
                .foregroundStyle(Theme.inkTertiary)
                .padding(10)
                .frame(minWidth: fitsColumn ? nil : height * 4 / 3, minHeight: height, alignment: .leading)
                .background(Theme.inset, in: shape)
                .accessibilityElement(children: .combine)
                .accessibilityIdentifier("transcript.image.unavailable")
            }
        }
        .task(id: image.id) {
            await load.run(reading: read)
        }
    }

    private var label: Text {
        if let name = image.image.name ?? image.image.path, !name.isEmpty { return Text(verbatim: name) }
        return Text("Image", comment: "VoiceOver label of a transcript image with no name.")
    }
}

/// An image opened to the full screen: pinch or double tap to look closer,
/// share it, close it.
struct ImageViewer: View {
    let image: AttachmentImage
    let shelf: TranscriptImageShelf

    @Environment(\.dismiss) private var dismiss
    @State private var picture: UIImage?

    var body: some View {
        NavigationStack {
            ZStack {
                if let picture {
                    ZoomableImage(picture: picture, name: name)
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(Theme.paper, ignoresSafeAreaEdges: .all)
            .navigationTitle(Text(verbatim: name))
            .toolbarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button {
                        dismiss()
                    } label: {
                        Label {
                            Text("Done", comment: "Toolbar button that closes the full-screen image.")
                        } icon: {
                            Image(systemName: "xmark")
                        }
                    }
                    .accessibilityIdentifier("imageViewer.done")
                }
                if let picture {
                    ToolbarItem(placement: .topBarTrailing) {
                        ShareLink(item: Image(uiImage: picture), preview: SharePreview(Text(verbatim: name), image: Image(uiImage: picture))) {
                            Label {
                                Text("Share", comment: "Toolbar button that shares the full-screen image.")
                            } icon: {
                                Image(systemName: "square.and.arrow.up")
                            }
                        }
                    }
                }
            }
        }
        .accessibilityIdentifier("imageViewer")
        .task {
            // The whole picture is decoded only when someone opens it.
            guard let data = shelf.load(for: image.image).data, let full = UIImage(data: data) else { return }
            picture = await full.byPreparingForDisplay() ?? full
        }
    }

    private var name: String {
        if let name = image.image.name, !name.isEmpty { return name }
        if let path = image.image.path, let last = path.split(separator: "/").last { return String(last) }
        return String(localized: "Image", comment: "Title of the full-screen view of an image with no name.")
    }
}

/// A picture that fits the screen and can be looked at closer.
struct ZoomableImage: View {
    let picture: UIImage
    let name: String

    /// How far in the person is; 1 fits the screen.
    @State private var zoom: CGFloat = 1
    /// The zoom when the pinch in progress began.
    @State private var pinchStart: CGFloat?

    private static let closest: CGFloat = 5
    private static let doubleTap: CGFloat = 2.5

    var body: some View {
        GeometryReader { proxy in
            let fitted = fittedSize(in: proxy.size)
            ScrollView([.horizontal, .vertical]) {
                Image(uiImage: picture)
                    .resizable()
                    .frame(width: fitted.width * zoom, height: fitted.height * zoom)
                    .frame(
                        minWidth: proxy.size.width, minHeight: proxy.size.height)
                    .accessibilityLabel(Text(verbatim: name))
                    .accessibilityAddTraits(.isImage)
                    .accessibilityZoomAction { action in
                        switch action.direction {
                        case .zoomIn: zoom = min(Self.closest, zoom * 1.5)
                        case .zoomOut: zoom = max(1, zoom / 1.5)
                        @unknown default: break
                        }
                    }
                    .onTapGesture(count: 2) {
                        zoom = zoom > 1 ? 1 : Self.doubleTap
                    }
                    .gesture(
                        MagnifyGesture()
                            .onChanged { value in
                                let start = pinchStart ?? zoom
                                pinchStart = start
                                zoom = min(Self.closest, max(1, start * value.magnification))
                            }
                            .onEnded { _ in pinchStart = nil }
                    )
            }
            .scrollBounceBehavior(.basedOnSize, axes: [.horizontal, .vertical])
            .scrollIndicators(.hidden)
        }
    }

    private func fittedSize(in container: CGSize) -> CGSize {
        let size = picture.size
        guard size.width > 0, size.height > 0, container.width > 0, container.height > 0 else { return .zero }
        let scale = min(container.width / size.width, container.height / size.height)
        return CGSize(width: size.width * scale, height: size.height * scale)
    }
}
