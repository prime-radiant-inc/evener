import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

struct WorkingFileView: View {
    let scope: SessionScope
    let file: WorkingFile

    @State private var content: WorkingFileContent?
    @State private var integrity: WorkingFileIntegrity = .verified
    @State private var failure: WorkingFileError?
    @State private var markdown = MarkdownContent()
    @State private var raw = false
    private enum ExportAction { case save, share }
    @State private var exporting: ExportAction?
    @State private var exported: URL?
    @State private var choosingDestination = false
    @State private var sharing = false
    @State private var enlargedImage: UIImage?
    @State private var exportFailure: (any Error)?
    @State private var reload = 0

    private var isMarkdown: Bool { ["md", "markdown", "mdown"].contains((file.name as NSString).pathExtension.lowercased()) }

    var body: some View {
        Group {
            if let failure {
                ContentUnavailableView {
                    Label("File unavailable", systemImage: "doc")
                } description: {
                    switch failure {
                    case .sessionChanged: Text("The session that opened this file has changed.")
                    case .refused(403): Text("This session does not have access to that path.")
                    case .refused(404): Text("The file is no longer at this path.")
                    case .refused(501): Text("Update Evener on the session’s host to read its files here.")
                    case .contentMismatch: Text("This file no longer matches the staged attachment.")
                    case .contentUnverified: Text("This file could not be verified against the staged attachment.")
                    default: Text("The hub couldn’t read this file.")
                    }
                } actions: {
                    Button("Try again") { reload += 1 }
                }
            } else if let content {
                ScrollView {
                    VStack(alignment: .leading, spacing: 14) {
                        Text(verbatim: file.shownPath(workingDirectory: scope.thread.model?.cwd))
                            .textStyle(.code).foregroundStyle(Theme.inkSecondary)
                            .textSelection(.enabled)
                        if integrity == .unverified {
                            Text("Preview unverified. Save or share the complete file to verify it against the staged attachment.")
                                .textStyle(.caption)
                                .foregroundStyle(Theme.inkSecondary)
                                .accessibilityIdentifier("file.unverified")
                        }
                        switch content {
                        case .text(let text, let truncated):
                            if truncated { Text("Showing the first 512 KB. Save the file for the complete contents.").textStyle(.caption) }
                            if isMarkdown && !raw {
                                MarkdownView(markdown, lazily: true).drawsMermaidDiagrams()
                            } else {
                                Text(verbatim: text).textStyle(.code).textSelection(.enabled)
                            }
                        case .image(let data):
                            if let image = UIImage(data: data) {
                                Button { enlargedImage = image } label: {
                                    Image(uiImage: image).resizable().scaledToFit()
                                }
                                .buttonStyle(.plain).accessibilityLabel(file.name)
                                .accessibilityHint("Opens the image for zooming")
                            } else { Text("Save the file to open this image.") }
                        case .binary(let size):
                            if let size {
                                Text(size, format: .byteCount(style: .file))
                                    .foregroundStyle(Theme.inkSecondary)
                            }
                            Button("Open in another app", systemImage: "square.and.arrow.up") { exporting = .share }
                                .disabled(exporting != nil)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(Metrics.pageMargin)
                    .accessibilityIdentifier("file.contents")
                }
                .refreshable { await load() }
            } else {
                ProgressView().accessibilityLabel("Reading file")
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .navigationTitle(Text(verbatim: file.name))
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            if isMarkdown, case .text = content {
                ToolbarItem { Button { raw.toggle() } label: {
                    if raw { Label("Rendered Markdown", systemImage: "text.document") }
                    else { Label("Markdown source", systemImage: "chevron.left.forwardslash.chevron.right") }
                } }
            }
            if content != nil {
                ToolbarItem { Button { exporting = .share } label: {
                    Label("Share file", systemImage: "square.and.arrow.up")
                }.disabled(exporting != nil).accessibilityIdentifier("file.share") }
                ToolbarItem { Button { exporting = .save } label: {
                    Label("Save file", systemImage: "square.and.arrow.down")
                }.disabled(exporting != nil).accessibilityIdentifier("file.save") }
            }
        }
        .task(id: reload) { await load() }
        .onChange(of: scope.thread.model?.imageSessionId) {
            content = nil
            reload += 1
        }
        .task(id: exporting) {
            guard let exporting else { return }
            var directory: URL?
            do {
                let folder = try FileManager.default.url(for: .itemReplacementDirectory, in: .userDomainMask,
                    appropriateFor: FileManager.default.temporaryDirectory, create: true)
                directory = folder
                let destination = folder.appending(component: file.name)
                try await scope.export(file, to: destination)
                try Task.checkCancellation()
                exported = destination
                switch exporting {
                case .save: choosingDestination = true
                case .share: sharing = true
                }
            } catch {
                if let directory { try? FileManager.default.removeItem(at: directory) }
                if !Task.isCancelled { exportFailure = error }
                self.exporting = nil
            }
        }
        .fileMover(isPresented: $choosingDestination, file: exported) { result in
            if case .failure(let error) = result, (error as NSError).code != NSUserCancelledError { exportFailure = error }
            discardExport()
        } onCancellation: { discardExport() }
        .sheet(isPresented: $sharing, onDismiss: discardExport) {
            if let exported { FileShareSheet(file: exported) }
        }
        .sheet(isPresented: Binding(get: { enlargedImage != nil }, set: { if !$0 { enlargedImage = nil } })) {
            if let enlargedImage {
                NavigationStack {
                    ZoomableImage(picture: enlargedImage, name: file.name)
                        .navigationTitle(Text(verbatim: file.name))
                        .navigationBarTitleDisplayMode(.inline)
                        .toolbar { Button("Done") { self.enlargedImage = nil } }
                }
            }
        }
        .onDisappear { if !sharing && !choosingDestination { discardExport() } }
        .alert("Couldn’t export the file", isPresented: Binding(
            get: { exportFailure != nil },
            set: { if !$0 { exportFailure = nil } }
        ), presenting: exportFailure) { _ in
            Button("OK") {}
        } message: { error in
            switch error as? WorkingFileError {
            case .exportNeedsHostUpdate(let host):
                Text("Update Evener on \(host) to save or share this file.")
            case .exportUpdateTargetUnknown(let hub, let host):
                Text("Saving and sharing require file downloads on both the paired hub (\(hub)) and the session’s host (\(host)). Check for updates on both.")
            case .contentMismatch:
                Text("This file does not match the staged attachment's content hash.")
            case .contentUnverified:
                Text("This file could not be verified against the staged attachment.")
            default: EmptyView()
            }
        }
    }

    private func discardExport() {
        if let exported { try? FileManager.default.removeItem(at: exported.deletingLastPathComponent()) }
        exported = nil
        exporting = nil
    }

    private func load() async {
        do {
            let next = try await scope.preview(file)
            if case .text(let source, _) = next.content, isMarkdown {
                await markdown.update(source, isStreaming: false).value
            }
            guard !Task.isCancelled else { return }
            content = next.content
            integrity = next.integrity
            failure = nil
        } catch {
            guard !Task.isCancelled else { return }
            failure = (error as? WorkingFileError) ?? .refused(0)
        }
    }
}

private struct FileShareSheet: UIViewControllerRepresentable {
    let file: URL

    func makeUIViewController(context: Context) -> UIActivityViewController {
        UIActivityViewController(activityItems: [file], applicationActivities: nil)
    }

    func updateUIViewController(_ controller: UIActivityViewController, context: Context) {}
}
