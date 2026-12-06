import EvenerCore
import EvenerDesign
import SwiftUI

struct LaunchAttachmentRow: View {
    let launch: LaunchStore
    @State private var error: String?

    var body: some View {
        HStack {
            AddMenu(count: launch.stagedAttachments.count, acceptsFiles: launch.acceptsFiles,
                    acceptsAttachments: !launch.knownForeignHarness,
                    preparing: launch.preparingAttachments, stage: stage,
                    pasteText: { launch.setPrompt(launch.prompt + $0) })
            Text("Attach to first message")
                .foregroundStyle(Theme.inkSecondary)
            Spacer()
            if launch.preparingAttachments > 0 { ProgressView() }
        }
        ForEach(launch.stagedAttachments) { item in
            HStack {
                Image(systemName: item.kind == .image ? "photo" : "doc")
                Text(verbatim: item.name ?? item.markerText).lineLimit(1)
                Spacer()
                Button(role: .destructive) {
                    launch.setStagedAttachments(launch.stagedAttachments.filter { $0.marker != item.marker })
                    launch.setPrompt(launch.prompt.replacingOccurrences(of: item.markerText, with: ""))
                } label: { Label("Remove attachment", systemImage: "xmark.circle") }
                    .labelStyle(.iconOnly)
            }
        }
        if launch.attachmentsUnsupported {
            if !launch.knownForeignHarness {
                Text("This host and harness must support files to start with these attachments.")
            } else {
                // An installed harness takes text only, whatever its
                // descriptor offers; the staged attachments stay removable.
                Text("This harness accepts only text. Remove the attachments to start.")
            }
        }
        if let error { Text(verbatim: error).foregroundStyle(Theme.ink) }
    }

    private func stage(_ sources: [AttachmentSource]) {
        error = nil
        let reads = sources.map { source in
            (source, launch.prepareAttachment {
                let item = try await source.prepared()
                return ComposerAttachment(marker: 0, kind: item.kind, mediaType: item.mediaType, data: item.data, name: item.name)
            })
        }
        Task {
            for (source, read) in reads {
                do { try await read.value }
                catch is CancellationError { continue }
                catch ComposerSubmitError.attachments(let rejection) {
                    error = String(localized: ComposerWords.problem(.attachment(rejection, source.kindIfRefused)))
                } catch AttachmentPreparationError.tooLarge {
                    error = String(localized: ComposerWords.problem(.attachment(.tooLarge, source.kindIfRefused)))
                } catch {
                    self.error = String(localized: ComposerWords.problem(.unreadable(source.kindIfRefused)))
                }
            }
        }
    }
}
