import EvenerCore
import EvenerDesign
import PhotosUI
import SwiftUI
import UniformTypeIdentifiers

/// One glass capsule holds the "+" menu, the draft's attachments and text,
/// the model and effort while the composer is active, and the trailing action
/// chosen by the send gate.
///
/// The draft is the store's. The field edits it in place, so every keystroke
/// is saved and the draft is there again after a fold, a rotation, another
/// session, or a relaunch.
///
/// This view reads nothing from the stores itself: the field, the chips,
/// the menu and the buttons each read what they show, so typing
/// re-evaluates the field and a streamed frame the buttons, and neither
/// the rest.
struct ComposerBar: View {
    let scope: SessionScope

    /// Picks being read and resized, which Send waits for.
    @State private var preparing = 0
    /// What the composer could not do, said once above it.
    @State private var problem: ComposerProblem?
    @State private var focused = false
    @State private var selection: TextSelection?
    @State private var invoked: SessionCommand?
    @State private var invocationDraft: ComposerDraft?
    @State private var restoreFocusAfterPicker = false
    @State private var submissionError: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if let issue = scope.composer.readIssue ?? scope.queueReadIssue {
                HStack {
                    Text(storageMessage(issue, draft: scope.composer.readIssue != nil))
                        .textStyle(.supporting)
                    Spacer()
                    Button("Try again") { scope.retrySavedWork() }
                }
                .padding(.bottom, 6)
            } else {
                ComposerNotice(scope: scope, problem: problem)
            }
            ComposerCapsule {
                AddMenu(count: scope.composer.draft.attachments.count, acceptsFiles: scope.thread.model?.capabilities.fileInput == true,
                        acceptsAttachments: scope.thread.model?.hasForeignHarness != true,
                        preparing: preparing, stage: stage, pasteText: appendPastedText) { prefix in
                    let text = scope.composer.draft.text
                    let space = text.last.map { $0.isWhitespace ? "" : " " } ?? ""
                    do { try scope.composer.setText(text + space + prefix); focused = true }
                    catch { problem = .draftNotSaved }
                }
                .disabled(scope.composer.readIssue != nil)
            } field: {
                VStack(alignment: .leading, spacing: 8) {
                    AttachmentChips(composer: scope.composer, preparing: preparing)
                    VStack(alignment: .leading, spacing: 2) {
                        ComposerField(scope: scope, preparing: preparing > 0, focused: $focused,
                                      selection: $selection, problem: $problem, send: send)
                        if showsModelEffort {
                            ComposerModelEffort(scope: scope, open: openPicker)
                        }
                    }
                }
                .disabled(scope.composer.readIssue != nil)
            } action: {
                ComposerActionButtons(scope: scope, preparing: preparing > 0, problem: $problem, send: send)
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("dock.composer")
        }
        .sheet(item: $invoked, onDismiss: {
            if restoreFocusAfterPicker {
                restoreFocusAfterPicker = false
                focused = true
            }
            invocationDraft = nil
        }) { command in
            SessionCommandSheet(command: command, scope: scope) {
                if let invocationDraft, scope.composer.draft == invocationDraft {
                    try scope.composer.setText("")
                }
            }
        }
        .alert("Couldn’t submit", isPresented: Binding(
            get: { submissionError != nil }, set: { if !$0 { submissionError = nil } })
        ) { Button("OK") {} } message: { Text(verbatim: submissionError ?? "") }
    }

    private var hasDraft: Bool {
        let draft = scope.composer.draft
        return !draft.text.isEmpty || !draft.attachments.isEmpty || !draft.separateSelections.isEmpty
    }

    private var showsModelEffort: Bool {
        focused || hasDraft || invoked != nil
    }

    private func openPicker(_ command: SessionCommand) {
        restoreFocusAfterPicker = focused
        invocationDraft = nil
        invoked = command
    }

    private func storageMessage(_ issue: SavedWorkReadIssue, draft: Bool) -> LocalizedStringResource {
        switch (issue, draft) {
        case (.cannotRead, true): "Your saved draft is temporarily unavailable."
        case (.cannotRead, false): "Your saved message queue is temporarily unavailable."
        case (.cannotDecode, true): "Evener couldn’t decode your saved draft. The original is still on this iPhone."
        case (.cannotDecode, false): "Evener couldn’t decode your saved message queue. The original is still on this iPhone."
        }
    }

    private func send() {
        let draft = scope.composer.draft
        if !draft.text.hasPrefix("/") || !draft.attachments.isEmpty || !draft.selections.isEmpty {
            ComposerSubmission(problem: $problem).run { try scope.composer.send() }
            return
        }
        Task {
            do {
                if let command = try await scope.submitComposer() {
                    invocationDraft = draft
                    invoked = command
                }
            } catch { submissionError = error.localizedDescription }
        }
    }

    /// Reads and resizes each pick off the main actor, then stages it. One
    /// at a time and in order, so several large photos are never all in
    /// memory at full size.
    private func stage(_ sources: [AttachmentSource]) {
        guard !sources.isEmpty else { return }
        let composer = scope.composer
        problem = nil
        preparing += sources.count
        Task {
            for source in sources {
                let prepared: PreparedAttachment
                do {
                    prepared = try await source.prepared()
                    preparing -= 1
                } catch AttachmentPreparationError.tooLarge {
                    preparing -= 1
                    problem = .attachment(.tooLarge, source.kindIfRefused)
                    continue
                } catch {
                    preparing -= 1
                    problem = .unreadable(source.kindIfRefused)
                    continue
                }
                do {
                    // The store checks the count and the sizes, and says
                    // which limit a pick breaks.
                    let text = composer.draft.text
                    let range: Range<String.Index>
                    if let selection, case .selection(let chosen) = selection.indices,
                       chosen.lowerBound >= text.startIndex, chosen.upperBound <= text.endIndex,
                       Range(NSRange(chosen, in: text), in: text) != nil {
                        range = chosen
                    } else {
                        range = text.endIndex..<text.endIndex
                    }
                    let item = try composer.addAttachment(kind: prepared.kind, mediaType: prepared.mediaType,
                                                          data: prepared.data, name: prepared.name, insertingAt: range)
                    let updated = composer.draft.text
                    if let anchor = composer.draft.attachmentAnchors.first(where: { $0.marker == item.marker }),
                       let inserted = anchor.range(in: updated, attachment: item) {
                        let end = inserted.upperBound
                        let caret = end != updated.endIndex && updated[end].isWhitespace ? updated.index(after: end) : end
                        selection = TextSelection(insertionPoint: caret)
                    }
                } catch ComposerSubmitError.attachments(let rejection) {
                    problem = .attachment(rejection, prepared.kind)
                } catch {
                    problem = .draftNotSaved
                }
            }
        }
    }

    private func appendPastedText(_ text: String) {
        do {
            try scope.composer.setText(scope.composer.draft.text + text)
            problem = nil
        } catch {
            problem = .draftNotSaved
        }
    }
}

/// What the composer could not do with the draft in front of the person.
enum ComposerProblem: Hashable {
    case attachment(AttachmentRejection, AttachmentKind)
    case unreadable(AttachmentKind)
    case draftNotSaved
}

// MARK: The "+" menu

/// Photo Library, Camera, Files and Paste, and the pickers they open.
struct AddMenu: View {
    let count: Int
    let acceptsFiles: Bool
    /// Whether anything may be attached at all: an installed harness takes
    /// text only, so its photo, camera and file actions are not offered.
    let acceptsAttachments: Bool
    let preparing: Int
    let stage: ([AttachmentSource]) -> Void
    let pasteText: (String) -> Void
    var insert: ((String) -> Void)? = nil

    @State private var picking: Picker?
    @State private var photos: [PhotosPickerItem] = []

    private enum Picker: Hashable {
        case photos, camera, files
    }

    var body: some View {
        let room = AttachmentLimits.maxAttachments - count - preparing
        Menu {
            if let insert {
                Button { insert("/") } label: { Label("Slash commands", systemImage: "command") }
                    .accessibilityHint("Browse commands and skills")
                Button { insert("@") } label: { Label("Mention file", systemImage: "at") }
                Divider()
            }
            // A full draft says why its attachment items are dimmed.
            if room <= 0 {
                Text(
                    "A message carries up to \(AttachmentLimits.maxAttachments) attachments",
                    comment: "Line in the composer's add menu once the draft holds as many attachments as a message can.")
            }
            if acceptsAttachments {
                item("dock.add.photos", "photo.on.rectangle", Text("Photo Library", comment: "Item of the composer's add menu.")) {
                    picking = .photos
                }
                .disabled(room <= 0)
                // A device with no camera has none to offer.
                if UIImagePickerController.isSourceTypeAvailable(.camera) {
                    item("dock.add.camera", "camera", Text("Camera", comment: "Item of the composer's add menu.")) {
                        picking = .camera
                    }
                    .disabled(room <= 0)
                }
                item("dock.add.files", "folder", Text("Files", comment: "Item of the composer's add menu.")) {
                    picking = .files
                }
                .disabled(room <= 0 || !acceptsFiles)
                Divider()
            }
            item(
                "dock.add.paste", "doc.on.clipboard",
                Text("Paste", comment: "Item of the composer's add menu: paste an image or text."), action: paste)
        } label: {
            AddLabel()
                .labelStyle(.iconOnly)
                .font(.system(.body, design: .default, weight: .medium))
                .foregroundStyle(Theme.ink)
                .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                .contentShape(Circle())
        }
        .buttonStyle(.plain)
        // A round control keeps its size at every text size, as the
        // design system's round buttons do; a long press shows it large.
        .dynamicTypeSize(...DynamicTypeSize.xxxLarge)
        .accessibilityShowsLargeContentViewer { AddLabel() }
        .accessibilityIdentifier("dock.add")
        .photosPicker(
            isPresented: presenting(.photos), selection: $photos, maxSelectionCount: max(1, room),
            matching: .images, preferredItemEncoding: .compatible
        )
        .onChange(of: photos) {
            guard !photos.isEmpty else { return }
            stage(photos.map(AttachmentSource.photo))
            photos = []
        }
        .fileImporter(isPresented: presenting(.files), allowedContentTypes: [.item], allowsMultipleSelection: true) {
            if case .success(let urls) = $0 { stage(urls.map(AttachmentSource.file)) }
        }
        .fullScreenCover(isPresented: presenting(.camera)) {
            CameraCapture { image in
                picking = nil
                if let image { stage([.image(image, name: nil)]) }
            }
            .background(Theme.cameraBackdrop, ignoresSafeAreaEdges: .all)
        }
    }

    /// Copy Link can put only URL representations on the iPhone pasteboard.
    /// Plain text takes precedence when the source supplies its own wording.
    private func paste() {
        let pasteboard = UIPasteboard.general
        // hasStrings also succeeds for a URL, and string then returns only the first address.
        let offersText = pasteboard.types.contains { UTType($0)?.conforms(to: .plainText) == true }
        if acceptsAttachments, pasteboard.hasImages, let images = pasteboard.images, !images.isEmpty {
            stage(images.map { .image($0, name: nil) })
        } else if (offersText || !pasteboard.hasURLs), let text = pasteboard.string, !text.isEmpty {
            pasteText(text)
        } else if pasteboard.hasURLs, let urls = pasteboard.urls, !urls.isEmpty {
            let files = urls.filter(\.isFileURL)
            if !files.isEmpty { stage(files.map(AttachmentSource.file)) }
            let addresses = urls.filter { !$0.isFileURL }.map(\.absoluteString)
            if !addresses.isEmpty { pasteText(addresses.joined(separator: " ")) }
        }
    }

    private func item(_ identifier: String, _ systemImage: String, _ title: Text, action: @escaping () -> Void)
        -> some View
    {
        Button(action: action) {
            Label {
                title
            } icon: {
                Image(systemName: systemImage)
            }
        }
        .accessibilityIdentifier(identifier)
    }

    private func presenting(_ picker: Picker) -> Binding<Bool> {
        Binding(get: { picking == picker }, set: { if !$0, picking == picker { picking = nil } })
    }
}

private struct AddLabel: View {
    var body: some View {
        Label {
            Text("Add to message", comment: "The composer's add button for attachments, commands, file mentions and paste.")
        } icon: {
            Image(systemName: "plus")
        }
    }
}

// MARK: The field

/// Reads what Send would do, which the field's placeholder says, and hands
/// the field only that: the session streams many frames a second, and the
/// field should not be rebuilt for them.
private struct ComposerField: View {
    let scope: SessionScope
    let preparing: Bool
    var focused: Binding<Bool>
    @Binding var selection: TextSelection?
    @Binding var problem: ComposerProblem?
    let send: () -> Void

    var body: some View {
        let actions = scope.composer.actions
        DraftField(
            scope: scope, decision: actions.sendDecision.action,
            sends: actions.send.isAvailable && !preparing && !scope.runningComposerCommand,
            steers: actions.steer.isAvailable && !preparing && !scope.runningComposerCommand,
            focused: focused, selection: $selection, problem: $problem, send: send)
    }
}

/// The draft's text, edited in the store.
private struct DraftField: View {
    @Environment(AppModel.self) private var app
    let scope: SessionScope
    private var composer: ComposerStore { scope.composer }
    let decision: SendQueueAction
    /// Whether Send would act now.
    let sends: Bool
    let steers: Bool
    var focused: Binding<Bool>
    @Binding var selection: TextSelection?
    @Binding var problem: ComposerProblem?
    let send: () -> Void

    @Environment(\.dynamicTypeSize) private var typeSize
    @Environment(\.verticalSizeClass) private var verticalSizeClass
    @Environment(\.quoteFocus) private var quoteFocus

    var body: some View {
        CompletionStrip(target: .session(scope), selection: $selection, focused: focused.wrappedValue, problem: $problem)
        ComposerTextView(
            text: { composer.draft.text },
            didEdit: { text, range in
                    guard text != composer.draft.text else { return }
                    do {
                        try composer.setText(text, replacing: range)
                        // A line about the draft as it was has been read
                        // once the person types on.
                        problem = nil
                    } catch {
                        problem = .draftNotSaved
                    }
                },
            selection: $selection, focused: focused, mentions: { composer.draft.mentions },
            attachmentRanges: {
                let draft = composer.draft
                return draft.attachmentAnchors.compactMap { anchor in
                    guard let item = draft.attachments.first(where: { $0.marker == anchor.marker }),
                          let range = anchor.range(in: draft.text, attachment: item) else { return nil }
                    return NSRange(range, in: draft.text)
                }
            },
            lines: mostLines, enterToSend: app.settings.enterToSend,
            send: { if sends { send() } },
            steer: { if steers { ComposerSubmission(problem: $problem).run { try composer.steer() } } })
        .overlay(alignment: .topLeading) {
            if composer.draft.text.isEmpty {
                ComposerWords.placeholder(decision).foregroundStyle(.placeholder)
                    .allowsHitTesting(false).accessibilityHidden(true)
            }
        }
        .shortcutCommands([.composer: { focused.wrappedValue = true }])
        .focusedValue(\.evenerDraftHasText, !composer.draft.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
        .onChange(of: quoteFocus.wrappedValue, initial: true) {
            guard quoteFocus.wrappedValue else { return }
            selection = TextSelection(insertionPoint: composer.draft.text.endIndex)
            focused.wrappedValue = true
            problem = nil
            quoteFocus.wrappedValue = false
        }
        .accessibilityLabel(ComposerWords.placeholder(decision))
    }

    /// The capsule grows to this many lines and then scrolls: fewer where
    /// the type is large or the window is short, so the transcript keeps
    /// room above the keyboard.
    private var mostLines: Int {
        let short = verticalSizeClass == .compact
        if typeSize >= .accessibility3 { return short ? 1 : 3 }
        if typeSize.isAccessibilitySize { return short ? 2 : 4 }
        return short ? 3 : 6
    }
}

// MARK: The trailing action

/// Send, Stop, and Steer, as the composer's store offers them now.
private struct ComposerActionButtons: View {
    let scope: SessionScope
    /// A pick is still being made ready, and the message waits for it.
    let preparing: Bool
    @Binding var problem: ComposerProblem?
    let send: () -> Void

    var body: some View {
        let composer = scope.composer
        let actions = composer.actions
        let submit = ComposerSubmission(problem: $problem)
        HStack(alignment: .bottom, spacing: 0) {
            if actions.steer.isAvailable, actions.primary == .send {
                SteerButton(disabled: preparing) { submit.run { try composer.steer() } }
            }
            switch actions.primary {
            case .stop:
                StopButton { submit.run { try composer.stop() } }
            case .send:
                InkIconButton(
                    ComposerWords.sendTitle(actions.sendDecision.action),
                    systemImage: actions.sendDecision.action == .queue ? "text.badge.plus" : "arrow.up"
                ) {
                    send()
                }
                .disabled(!actions.send.isAvailable || preparing || scope.runningComposerCommand)
                // Command-Return sends while the field has the keyboard
                // (the field handles the press itself) and while it does
                // not.
                .keyboardShortcut(.return, modifiers: .command)
                .accessibilityHint(ComposerWords.sendHint(actions.send, preparing: preparing))
                .accessibilityIdentifier("dock.send")
            }
        }
    }
}

/// Runs one of the composer's verbs, and puts a refusal into words above
/// the composer.
@MainActor
private struct ComposerSubmission {
    @Binding var problem: ComposerProblem?

    /// Whether the store took the verb.
    @discardableResult
    func run(_ verb: () throws -> MutationRecord) -> Bool {
        do {
            _ = try verb()
            problem = nil
            return true
        } catch ComposerSubmitError.attachments(let rejection) {
            problem = .attachment(rejection, .file)
        } catch ComposerSubmitError.unavailable, ComposerSubmitError.threadUnknown {
            // The gate changed between the frame and the press; the button
            // already shows what is on offer now.
        } catch {
            problem = .draftNotSaved
        }
        return false
    }
}

/// Keeps interruption available while the composer is hidden, except where
/// a pending approval's Deny is the way out and Stop would take room from
/// the transcript.
struct DockStop: View {
    let scope: SessionScope
    @State private var problem: ComposerProblem?

    var body: some View {
        VStack(alignment: .trailing, spacing: 4) {
            if let problem { ComposerNotice(scope: scope, problem: problem) }
            StopButton { ComposerSubmission(problem: $problem).run { try scope.composer.stop() } }
        }
        .frame(maxWidth: .infinity, alignment: .trailing)
        .fixedSize(horizontal: false, vertical: true)
    }
}

/// Stop takes Send's place the moment the agent starts working and the
/// draft is empty, which is often the moment after a Send. It acts only
/// once it has been on screen for half a second, so the second tap of a
/// double tap on Send cannot stop the work it just started.
private struct StopButton: View {
    /// Asks the store to stop; whether it took the request.
    let stop: () -> Bool

    @State private var armed = false
    /// The store took a Stop; the session says when it has stopped. A Stop
    /// the store refused leaves the button ready to try again.
    @State private var pressed = false

    private static let armingDelay: Duration = .milliseconds(500)

    var body: some View {
        InkIconButton("Stop", systemImage: "stop.fill") {
            guard armed, !pressed else { return }
            pressed = stop()
        }
        .disabled(pressed)
        .task {
            try? await Task.sleep(for: Self.armingDelay)
            armed = !Task.isCancelled
        }
        .accessibilityIdentifier("dock.stop")
    }
}

/// Steer: the message changes the work underway instead of waiting for the
/// turn to end.
private struct SteerButton: View {
    let disabled: Bool
    let steer: () -> Void

    var body: some View {
        Button(action: steer) {
            SteerLabel()
                .labelStyle(.titleOnly)
                .font(.system(.subheadline, design: .default, weight: .semibold))
                .foregroundStyle(Theme.ink)
                .padding(.horizontal, 12)
                // The capsule matches the ink disc beside it, inside a
                // target as tall as any other.
                .frame(height: 34)
                .background(Theme.wash, in: Capsule())
                .frame(minHeight: Metrics.minimumTarget)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(disabled)
        .opacity(disabled ? 0.35 : 1)
        .dynamicTypeSize(...DynamicTypeSize.xxxLarge)
        .accessibilityShowsLargeContentViewer { SteerLabel() }
        .accessibilityHint(
            Text("Changes the work underway with this message", comment: "VoiceOver hint of the composer's Steer button."))
        .accessibilityIdentifier("dock.steer")
    }
}

private struct SteerLabel: View {
    var body: some View {
        Label {
            Text("Steer", comment: "Composer button: send the message into the work underway.")
        } icon: {
            Image(systemName: "arrow.turn.up.right")
        }
    }
}

// MARK: The line above the composer

/// One line above the composer when something about the draft needs saying:
/// why it cannot be sent, why a pick was refused, or that a message like it
/// may already have arrived.
private struct ComposerNotice: View {
    let scope: SessionScope
    let problem: ComposerProblem?

    var body: some View {
        let kind = kind
        ZStack(alignment: .leading) {
            if let kind {
                Text(ComposerWords.notice(kind))
                .textStyle(.caption)
                .foregroundStyle(Theme.ink)
                .padding(.horizontal, 12)
                .padding(.vertical, 7)
                .glassEffect(.regular, in: RoundedRectangle(cornerRadius: 17, style: .continuous))
                .frame(maxWidth: .infinity, alignment: .leading)
                .accessibilityIdentifier("dock.notice")
                .padding(.bottom, ConversationDock.gap)
            }
        }
        // VoiceOver hears the line when it arrives and when it changes.
        .onChange(of: kind, initial: true) {
            if let kind { AccessibilityNotification.Announcement(String(localized: ComposerWords.notice(kind))).post() }
        }
    }

    private var kind: ComposerNoticeKind? {
        if let problem { return .problem(problem) }
        // A saved foreign harness waits for the person's own Resume; the
        // reconnect bar in the composer's place says so, and this line never
        // calls the wait a recovery.
        if scope.thread.model?.needsHarnessReconnect == true { return nil }
        let composer = scope.composer
        let actions = composer.actions
        // A Send dimmed until the session's read says how it can go says so,
        // even over an earlier copy's line.
        if actions.send == .unavailable(.gate(.awaitingRead)) { return .blocked(.awaitingRead) }
        if let delivery = composer.earlierCopyDelivery { return .earlierCopy(delivery) }
        if case .unavailable(.unsupported(let input)) = actions.send { return .unsupported(input) }
        if case .unavailable(.gate(let reason)) = actions.send { return .blocked(reason) }
        // A session that can take nothing at all says so even to an empty
        // draft; one that is only momentarily busy does not.
        if actions.sendDecision.action == .none, ComposerWords.saidToAnEmptyDraft(actions.sendDecision.reason) {
            return .blocked(actions.sendDecision.reason)
        }
        return nil
    }
}

// MARK: The camera

/// The system camera, for one photo.
private struct CameraCapture: UIViewControllerRepresentable {
    /// The photo taken, or nil when the person cancelled.
    let finish: (UIImage?) -> Void

    func makeCoordinator() -> Coordinator {
        Coordinator(finish: finish)
    }

    func makeUIViewController(context: Context) -> UIImagePickerController {
        let controller = UIImagePickerController()
        controller.sourceType = .camera
        controller.delegate = context.coordinator
        return controller
    }

    func updateUIViewController(_ controller: UIImagePickerController, context: Context) {}

    final class Coordinator: NSObject, UIImagePickerControllerDelegate, UINavigationControllerDelegate {
        private let finish: (UIImage?) -> Void

        init(finish: @escaping (UIImage?) -> Void) {
            self.finish = finish
        }

        func imagePickerController(
            _ picker: UIImagePickerController, didFinishPickingMediaWithInfo info: [UIImagePickerController.InfoKey: Any]
        ) {
            finish(info[.originalImage] as? UIImage)
        }

        func imagePickerControllerDidCancel(_ picker: UIImagePickerController) {
            finish(nil)
        }
    }
}
