import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

/// The images a call returned, each at the width of the page.
struct EvidenceImages: View {
    let scope: SessionScope
    let images: [ItemImage]

    var body: some View {
        ForEach(images, id: \.src) { image in
            EvidenceImage(scope: scope, image: image)
        }
    }
}

/// One image, read through the session so the hub's token goes with it.
/// A hub out of reach is asked again, with growing pauses, for as long as
/// the image is on screen.
private struct EvidenceImage: View {
    let scope: SessionScope
    let image: ItemImage

    @State private var loaded: UIImage?
    @State private var failure: TranscriptImageError?

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Group {
                if let loaded {
                    Image(uiImage: loaded)
                        .resizable()
                        .scaledToFit()
                        .frame(maxWidth: loaded.size.width)
                        .clipShape(RoundedRectangle(cornerRadius: Radius.block, style: .continuous))
                        .accessibilityLabel(caption.map { Text(verbatim: $0) } ?? Text("Image", comment: "VoiceOver: an image a tool returned, with no name."))
                } else if let failure, failure != .unreachable {
                    EvidenceNote(Self.words(for: failure))
                } else {
                    // Held to a photo's shape while it loads, so the page
                    // does not jump when it arrives.
                    Theme.inset
                        .aspectRatio(4 / 3, contentMode: .fit)
                        .clipShape(RoundedRectangle(cornerRadius: Radius.block, style: .continuous))
                        .accessibilityHidden(true)
                }
            }
            if let caption {
                Text(verbatim: caption)
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
                    .lineLimit(2)
                    .truncationMode(.middle)
                    .accessibilityHidden(true)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("evidence.image")
        .task(id: image.src) { await load() }
    }

    private var caption: String? {
        image.path ?? image.name
    }

    private func load() async {
        var attempt = 0
        while !Task.isCancelled {
            do {
                let data = try await scope.imageData(for: image)
                if let decoded = UIImage(data: data) {
                    loaded = decoded
                    failure = nil
                } else {
                    failure = .unavailable
                }
                return
            } catch let error as TranscriptImageError where error != .unreachable {
                failure = error
                return
            } catch {
                failure = .unreachable
                attempt += 1
                try? await Task.sleep(for: .seconds(min(30, 1 << min(attempt, 5))))
            }
        }
    }

    private static func words(for failure: TranscriptImageError) -> Text {
        switch failure {
        case .unavailable:
            Text("This image is no longer available", comment: "Evidence: a tool's image the hub no longer has.")
        case .refused(let status):
            Text("The hub refused this image (\(status))", comment: "Evidence: the hub refused to serve an image. The variable is the HTTP status.")
        case .tooLarge:
            Text("This image is too large to show", comment: "Evidence: an image past the size the app shows.")
        case .unreachable:
            Text(verbatim: "")
        }
    }
}
