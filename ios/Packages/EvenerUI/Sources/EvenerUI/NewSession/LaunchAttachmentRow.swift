import EvenerCore
import EvenerDesign
import SwiftUI

/// The composer's "+" menu for a first message: Photo Library, Camera, Files
/// and Paste, staging what it picks into the launch's prompt. What a pick
/// could not do is reported through `problem`, for the chips to say.
struct LaunchAddMenu: View {
    let launch: LaunchStore
    @Binding var selection: TextSelection?
    @Binding var problem: String?
    let insert: (String) -> Void

    var body: some View {
        AddMenu(count: launch.stagedAttachments.count, acceptsFiles: launch.acceptsFiles,
                acceptsAttachments: !launch.knownForeignHarness,
                preparing: launch.preparingAttachments, stage: stage,
                pasteText: insert)
    }

    private func stage(_ sources: [AttachmentSource]) {
        problem = nil
        let reads = sources.map { source in
            (source, launch.prepareAttachment(insertingAt: { text in
                composerInsertionRange(selection, in: text)
            }, didStage: moveCaret) {
                let item = try await source.prepared()
                return ComposerAttachment(marker: 0, kind: item.kind, mediaType: item.mediaType, data: item.data, name: item.name)
            })
        }
        Task {
            for (source, read) in reads {
                do { try await read.value }
                catch is CancellationError { continue }
                catch ComposerSubmitError.attachments(let rejection) {
                    problem = String(localized: ComposerWords.problem(.attachment(rejection, source.kindIfRefused)))
                } catch AttachmentPreparationError.tooLarge {
                    problem = String(localized: ComposerWords.problem(.attachment(.tooLarge, source.kindIfRefused)))
                } catch {
                    problem = String(localized: ComposerWords.problem(.unreadable(source.kindIfRefused)))
                }
            }
        }
    }

    private func moveCaret(after item: ComposerAttachment) {
        let prompt = launch.prompt
        guard let anchor = launch.promptAttachmentAnchors.first(where: { $0.marker == item.marker }),
              let range = anchor.range(in: prompt, attachment: item) else { return }
        let end = range.upperBound
        let caret = end != prompt.endIndex && prompt[end].isWhitespace ? prompt.index(after: end) : end
        selection = TextSelection(insertionPoint: caret)
    }
}

/// The attachments staged for the first message, each with a way to take it
/// out, and what went wrong with the last pick or what holds them back.
struct LaunchAttachmentChips: View {
    let launch: LaunchStore
    /// What the last pick could not do.
    let problem: String?

    var body: some View {
        ForEach(launch.stagedAttachments) { item in
            HStack {
                Image(systemName: item.kind == .image ? "photo" : "doc")
                Text(verbatim: item.name ?? item.markerText).lineLimit(1)
                Spacer()
                Button(role: .destructive) {
                    launch.removeAttachment(marker: item.marker)
                } label: { Label("Remove attachment", systemImage: "xmark.circle") }
                    .labelStyle(.iconOnly)
                    // A Form row fires every default-styled button in it on one
                    // tap, so this one takes its own taps, as the composer's does.
                    .buttonStyle(.plain)
            }
        }
        if launch.preparingAttachments > 0 { ProgressView() }
        if launch.attachmentsUnsupported {
            if !launch.knownForeignHarness {
                Text("This host and harness must support files to start with these attachments.")
            } else {
                // An installed harness takes text only, whatever its
                // descriptor offers; the staged attachments stay removable.
                Text("This harness accepts only text. Remove the attachments to start.")
            }
        }
        if let problem {
            Text(verbatim: problem).foregroundStyle(Theme.ink)
        }
    }
}
