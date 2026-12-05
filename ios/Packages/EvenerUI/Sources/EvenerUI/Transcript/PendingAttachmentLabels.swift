import AppWireTypes
import EvenerDesign
import SwiftUI

/// A queued attachment has a name and sometimes a staged byte count, before it has a recorded file path.
struct PendingAttachmentLabels: View {
    let items: [InputItem]
    let count: Int

    var body: some View {
        ForEach(Array(items.enumerated()), id: \.offset) { _, item in
            let isImage = item.type == "image"
            Label {
                HStack(spacing: 5) {
                    if item.name.isEmpty { Text(isImage ? "Image" : "File") }
                    else { Text(verbatim: item.name).lineLimit(2).truncationMode(.middle) }
                    if !isImage, let size = item.metadata["size"].flatMap(Int64.init), size >= 0 {
                        Text(size, format: .byteCount(style: .file))
                            .foregroundStyle(Theme.inkTertiary)
                    }
                }
            } icon: { Image(systemName: isImage ? "photo" : "paperclip") }
            .textStyle(.caption)
            .foregroundStyle(Theme.inkSecondary)
        }
        if count > items.count {
            Text("^[\(count - items.count) attachment](inflect: true)")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
        }
    }
}
