import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// A queued attachment has a name and sometimes a staged byte count. A file
/// whose projection names its staged path opens through the document viewer.
struct PendingAttachmentLabels: View {
    let items: [InputItem]
    let count: Int
    let model: ThreadModel?
    @Environment(AppModel.self) private var app

    var body: some View {
        ForEach(Array(items.enumerated()), id: \.offset) { _, item in
            let isImage = item.type == "image"
            let label = Label {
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
            if !isImage, let model, let file = WorkingFile(pendingFile: item, model: model) {
                Button { app.router.push(.document(file)) } label: { label }
                    .frame(minHeight: Metrics.minimumTarget)
                    .accessibilityIdentifier("pending.openFile")
            } else {
                label
            }
        }
        if count > items.count {
            Text("^[\(count - items.count) attachment](inflect: true)")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
        }
    }
}
