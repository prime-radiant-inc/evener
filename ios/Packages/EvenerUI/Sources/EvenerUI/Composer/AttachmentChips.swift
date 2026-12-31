import EvenerCore
import EvenerDesign
import SwiftUI

/// The draft's attachments, above the text: a thumbnail for an image, a name
/// for a file, each with its own remove button. They wrap; at accessibility
/// text sizes and in a short window, where wrapped rows would take the
/// field's room, they scroll sideways in one row. A pick still being read or
/// resized holds its place at the end.
struct AttachmentChips: View {
    let composer: ComposerStore
    /// How many picks are still being made ready.
    let preparing: Int

    @Environment(\.dynamicTypeSize) private var typeSize
    @Environment(\.verticalSizeClass) private var verticalSizeClass

    var body: some View {
        let chips = composer.draft.attachments.map(AttachmentChipItem.init)
        if !chips.isEmpty || preparing > 0 {
            Group {
                if typeSize.isAccessibilitySize || verticalSizeClass == .compact {
                    ScrollView(.horizontal) {
                        HStack(alignment: .center, spacing: 8) { items(chips) }
                    }
                    .scrollIndicators(.hidden)
                    .scrollBounceBehavior(.basedOnSize, axes: .horizontal)
                } else {
                    WrappingRows(spacing: 8) { items(chips) }
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
            }
            .padding(.top, 10)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("dock.attachments")
        }
    }

    @ViewBuilder private func items(_ chips: [AttachmentChipItem]) -> some View {
        ForEach(chips) { chip in
            AttachmentChip(item: chip, composer: composer)
        }
        ForEach(0..<preparing, id: \.self) { _ in
            PreparingChip()
        }
    }
}

/// Wrap at each view's natural width. Board filters share spare room on
/// each row; attachment chips keep their natural size.
struct WrappingRows: Layout {
    var spacing: CGFloat
    var fillsWidth = false

    /// Where views of these sizes stand in `width`, in their order.
    func frames(of sizes: [CGSize], in width: CGFloat) -> [CGRect] {
        var rows: [[CGSize]] = []
        var used: CGFloat = 0
        for size in sizes {
            if rows.isEmpty || used + spacing + size.width > width {
                rows.append([size])
                used = size.width
            } else {
                rows[rows.count - 1].append(size)
                used += spacing + size.width
            }
        }
        var frames: [CGRect] = []
        var top: CGFloat = 0
        for row in rows {
            let height = row.map(\.height).max() ?? 0
            let occupied = row.reduce(0) { $0 + $1.width } + spacing * CGFloat(row.count - 1)
            let extra = fillsWidth && width.isFinite ? max(0, width - occupied) / CGFloat(row.count) : 0
            var leading: CGFloat = 0
            for var size in row {
                size.width += extra
                frames.append(CGRect(origin: CGPoint(x: leading, y: top + (height - size.height) / 2), size: size))
                leading += size.width + spacing
            }
            top += height + spacing
        }
        return frames
    }

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let frames = frames(of: subviews, in: proposal.width ?? .infinity)
        return CGSize(width: frames.map(\.maxX).max() ?? 0, height: frames.map(\.maxY).max() ?? 0)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        for (view, frame) in zip(subviews, frames(of: subviews, in: bounds.width)) {
            view.place(
                at: CGPoint(x: bounds.minX + frame.minX, y: bounds.minY + frame.minY),
                proposal: ProposedViewSize(frame.size))
        }
    }

    private func frames(of subviews: Subviews, in width: CGFloat) -> [CGRect] {
        let sizes = subviews.map { view in
            let own = view.sizeThatFits(.unspecified)
            return own.width <= width ? own : view.sizeThatFits(ProposedViewSize(width: width, height: nil))
        }
        return frames(of: sizes, in: width)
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
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        content
            .accessibilityElement(children: .contain)
            .task(id: item.marker) {
                guard item.kind == .image, thumbnail == nil,
                    let data = composer.draft.attachments.first(where: { $0.marker == item.marker })?.data
                else { return }
                thumbnail = await Self.thumbnail(of: data, side: Int(min(side, 96) * displayScale))
            }
    }

    @ViewBuilder private var content: some View {
        let shape = RoundedRectangle(cornerRadius: Radius.chip, style: .continuous)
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
            .overlay(alignment: .topTrailing) {
                removeButton {
                    Image(systemName: "xmark.circle.fill")
                        .symbolRenderingMode(.palette)
                        .foregroundStyle(Theme.onInk, Theme.ink)
                        .font(.system(.body, design: .default, weight: .semibold))
                        .padding(4)
                        .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget, alignment: .topTrailing)
                }
            }
        case .file:
            HStack(alignment: .center, spacing: 6) {
                HStack(alignment: .center, spacing: 6) {
                    Image(systemName: "doc")
                        .font(.footnote)
                        .foregroundStyle(Theme.inkTertiary)
                        .accessibilityHidden(true)
                    Text(verbatim: item.name ?? "")
                        .textStyle(.code)
                        .foregroundStyle(Theme.ink)
                        .lineLimit(typeSize.isAccessibilitySize ? 2 : 1)
                        .truncationMode(.middle)
                }
                .accessibilityElement()
                .accessibilityLabel(label)
                .accessibilityIdentifier("dock.attachment")
                // The glyph is small and the target is not: the target runs
                // past the glyph's place without growing the chip.
                removeButton {
                    Image(systemName: "xmark")
                        .font(.footnote)
                        .foregroundStyle(Theme.inkTertiary)
                        .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                }
                .padding(.horizontal, -12)
                .padding(.vertical, -6)
            }
            .padding(.leading, 8)
            .padding(.trailing, 6)
            .frame(maxWidth: 220, minHeight: 32, alignment: .leading)
            .background(Theme.wash, in: shape)
        }
    }

    private func removeButton<Glyph: View>(@ViewBuilder glyph: () -> Glyph) -> some View {
        Button {
            try? composer.removeAttachment(marker: item.marker)
        } label: {
            glyph().contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(removeLabel)
        .accessibilityIdentifier("dock.attachment.remove")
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
        RoundedRectangle(cornerRadius: Radius.chip, style: .continuous)
            .fill(Theme.wash)
            .frame(width: side, height: side)
            .overlay {
                AfterAMoment { ProgressView() }
            }
            .accessibilityElement()
            .accessibilityLabel(Text("Preparing attachment", comment: "VoiceOver label of an attachment still being read or resized."))
    }
}
