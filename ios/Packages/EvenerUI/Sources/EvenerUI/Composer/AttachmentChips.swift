import EvenerCore
import EvenerDesign
import SwiftUI

/// The draft's attachments, in a row above the text: a thumbnail for an
/// image, a name for a file, each with its own remove button. A pick still
/// being read or resized holds its place at the end.
struct AttachmentChips: View {
    let composer: ComposerStore
    /// How many picks are still being made ready.
    let preparing: Int

    var body: some View {
        let chips = composer.draft.attachments.map(AttachmentChipItem.init)
        if !chips.isEmpty || preparing > 0 {
            ScrollView(.horizontal) {
                HStack(alignment: .center, spacing: 8) {
                    ForEach(chips) { chip in
                        AttachmentChip(item: chip, composer: composer)
                    }
                    ForEach(0..<preparing, id: \.self) { _ in
                        PreparingChip()
                    }
                }
                // Room for the remove buttons, which sit on the chips' top
                // trailing corners.
                .padding(.top, AttachmentChip.removeOverhang)
                .padding(.trailing, 16)
            }
            .scrollIndicators(.hidden)
            .scrollBounceBehavior(.basedOnSize, axes: .horizontal)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("dock.attachments")
        }
    }
}

/// What a chip shows. It leaves the attachment's bytes in the store, so a
/// draft with photos in it is compared by a few words per keystroke.
struct AttachmentChipItem: Identifiable, Hashable {
    var marker: Int
    var kind: AttachmentKind
    var name: String?

    var id: Int { marker }

    init(_ attachment: ComposerAttachment) {
        marker = attachment.marker
        kind = attachment.kind
        name = attachment.name
    }
}

private struct AttachmentChip: View {
    let item: AttachmentChipItem
    let composer: ComposerStore

    @State private var thumbnail: UIImage?
    @ScaledMetric(relativeTo: .body) private var side: CGFloat = 56
    @Environment(\.displayScale) private var displayScale

    static let removeOverhang: CGFloat = 6
    private static let corner: CGFloat = 12

    var body: some View {
        content
            .overlay(alignment: .topTrailing) {
                Button {
                    try? composer.removeAttachment(marker: item.marker)
                } label: {
                    Image(systemName: "xmark.circle.fill")
                        .symbolRenderingMode(.palette)
                        .foregroundStyle(Theme.onInk, Theme.ink)
                        .font(.system(.body, design: .default, weight: .semibold))
                        // The mark is small and the target is not.
                        .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget, alignment: .topTrailing)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .offset(x: Self.removeOverhang, y: -Self.removeOverhang)
                .accessibilityLabel(removeLabel)
                .accessibilityIdentifier("dock.attachment.remove")
            }
            .accessibilityElement(children: .contain)
            .task(id: item.marker) {
                guard item.kind == .image, thumbnail == nil,
                    let data = composer.draft.attachments.first(where: { $0.marker == item.marker })?.data
                else { return }
                thumbnail = await Self.thumbnail(of: data, side: Int(min(side, 96) * displayScale))
            }
    }

    @ViewBuilder private var content: some View {
        let shape = RoundedRectangle(cornerRadius: Self.corner, style: .continuous)
        switch item.kind {
        case .image:
            // A thumbnail shows what it is; growing it with the text would
            // only take the field's room.
            let side = min(side, 96)
            ZStack {
                Theme.wash
                if let thumbnail {
                    Image(uiImage: thumbnail)
                        .resizable()
                        .scaledToFill()
                }
            }
            .frame(width: side, height: side)
            .clipShape(shape)
            .overlay { shape.strokeBorder(Theme.hairline, lineWidth: 1) }
            .accessibilityElement()
            .accessibilityLabel(label)
            .accessibilityAddTraits(.isImage)
            .accessibilityIdentifier("dock.attachment")
        case .file:
            HStack(alignment: .center, spacing: 8) {
                Image(systemName: "doc")
                    .foregroundStyle(Theme.inkSecondary)
                    .accessibilityHidden(true)
                Text(verbatim: item.name ?? "")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.ink)
                    .lineLimit(2)
                    .truncationMode(.middle)
            }
            .padding(.leading, 12)
            .padding(.trailing, 28)
            .frame(maxWidth: 220, minHeight: min(side, 96), alignment: .leading)
            .background(Theme.wash, in: shape)
            .accessibilityElement()
            .accessibilityLabel(label)
            .accessibilityIdentifier("dock.attachment")
        }
    }

    private var label: Text {
        switch (item.kind, item.name) {
        case (.image, let name?) where !name.isEmpty:
            Text("Image, \(name)", comment: "VoiceOver label of an attached image. The placeholder is its file name.")
        case (.image, _):
            Text("Image", comment: "VoiceOver label of an attached image with no name.")
        case (.file, let name?) where !name.isEmpty:
            Text("File, \(name)", comment: "VoiceOver label of an attached file. The placeholder is its file name.")
        case (.file, _):
            Text("File", comment: "VoiceOver label of an attached file with no name.")
        }
    }

    private var removeLabel: Text {
        if let name = item.name, !name.isEmpty {
            return Text("Remove \(name)", comment: "VoiceOver label of the button that removes an attachment. The placeholder is its file name.")
        }
        return item.kind == .image
            ? Text("Remove image", comment: "VoiceOver label of the button that removes an attached image.")
            : Text("Remove file", comment: "VoiceOver label of the button that removes an attached file.")
    }

    @concurrent
    private static func thumbnail(of data: Data, side: Int) async -> UIImage? {
        ImagePreparer.thumbnail(data: data, side: side)
    }
}

/// The place of a pick still being read or resized. It says so only if that
/// takes more than a moment.
private struct PreparingChip: View {
    @ScaledMetric(relativeTo: .body) private var side: CGFloat = 56

    var body: some View {
        let side = min(side, 96)
        RoundedRectangle(cornerRadius: 12, style: .continuous)
            .fill(Theme.wash)
            .frame(width: side, height: side)
            .overlay {
                AfterAMoment { ProgressView() }
            }
            .accessibilityElement()
            .accessibilityLabel(Text("Preparing attachment", comment: "VoiceOver label of an attachment still being read or resized."))
    }
}
