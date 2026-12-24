import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// A shell job's log: its command and state, then its output. While the
/// job runs the log follows the newest line; scrolling up stops it there,
/// and a button brings it back to the end. Earlier output loads as the
/// person scrolls to the top. Pushed inside the conversation's stack.
///
/// The output is read only while the log is on screen.
struct JobLogView: View {
    let scope: SessionScope
    let ownerRef: String
    let jobId: String

    @State private var observation: ActivityObservation?

    var body: some View {
        let output = scope.jobOutput(ownerRef: ownerRef, jobId: jobId)
        let job = job
        JobLog(job: job, jobId: jobId, output: output)
            .navigationTitle(Text("Job log", comment: "Title of a background job's log; its command and intent head the page."))
            .toolbarTitleDisplayMode(.inline)
            .toolbar { JobLogToolbar(job: job, output: output) }
            .background(Theme.paper, ignoresSafeAreaEdges: .all)
            // A log that comes back on screen without being made again (a
            // fold or a column change can do that) reads its output again;
            // `onChange` below fires only when the job changes.
            .onAppear {
                observation = scope.activity.observe(.jobs)
                output.update(job, inFront: true)
            }
            .onDisappear {
                observation?.release()
                observation = nil
                output.update(job, inFront: false)
            }
            .onChange(of: job, initial: true) {
                output.update(job, inFront: true)
            }
    }

    private var job: JobActivityJob? {
        scope.activity.jobs.rows.first { $0.jobId == jobId && $0.ownerRef == ownerRef }
    }
}

/// The lines of what is loaded, read away from the main actor.
private struct LoadedLog: Equatable {
    var earlier: [JobLogLine] = []
    var lines: [JobLogLine] = []
    /// Bytes between the earlier lines and the rest that are not loaded.
    var gapBytes = 0
}

private struct JobLog: View {
    let job: JobActivityJob?
    let jobId: String
    let output: JobOutputStore

    @State private var log = LoadedLog()
    @State private var following = true
    @State private var position = ScrollPosition(idType: Int.self)

    var body: some View {
        let window = output.window
        ScrollView {
            let isEmpty = log.earlier.isEmpty && log.lines.isEmpty
            LazyVStack(alignment: .leading, spacing: 0) {
                JobLogHeader(job: job, jobId: jobId)
                    .padding(.bottom, Space.s)
                if !isEmpty {
                    GroupLabel("Output")
                        .padding(.horizontal, Metrics.pageMargin)
                        .padding(.bottom, Space.s)
                    LogBlockEdge(edge: .top)
                }
                if let window {
                    if window.hasOlder {
                        EarlierOutputLoader(output: output)
                            .logMargins()
                    } else if window.pruned {
                        LogCaption(Text("Earlier output is no longer kept", comment: "Job log: the hub discarded the start of this job's output."))
                            .logMargins(inBlock: !isEmpty)
                    }
                }
                ForEach(log.earlier) { line in
                    JobLogLineView(line: line).equatable()
                }
                if log.gapBytes > 0 {
                    LogCaption(Text("\(byteCount(log.gapBytes)) not loaded", comment: "Job log: output between two loaded stretches that was skipped. The variable is its size."))
                        .logMargins()
                }
                ForEach(log.lines) { line in
                    JobLogLineView(line: line).equatable()
                }
                if !isEmpty { LogBlockEdge(edge: .bottom) }
                LogStatus(output: output, job: job, isEmpty: isEmpty)
            }
            .padding(.vertical, 12)
            .scrollTargetLayout()
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("jobLog")
        }
        .accessibilityIdentifier("jobLog.output")
        // Lines scrolled sideways stop at the safe area's sides, so none
        // runs under a bar on one side; they still pass under the bars
        // above and below as the log scrolls.
        .mask { Rectangle().ignoresSafeArea(edges: .vertical) }
        .scrollPosition($position, anchor: .top)
        // A short log sits under its header; a long one opens at its end.
        .defaultScrollAnchor(.top, for: .alignment)
        .defaultScrollAnchor(.bottom, for: .initialOffset)
        // Only the person's own scrolling decides whether the log follows:
        // a drag stops it, and coming to rest at the end starts it again. A
        // scroll the log makes itself leaves it as it is.
        .onScrollPhaseChange { old, phase, context in
            switch phase {
            case .interacting:
                following = false
            case .idle where old == .interacting || old == .decelerating:
                following = Self.isAtEnd(context.geometry)
            default:
                break
            }
        }
        .safeAreaInset(edge: .bottom, alignment: .trailing, spacing: 0) {
            if !following {
                GlassIconButton(
                    LocalizedStringResource("Jump to the end", comment: "Button on a job log: scrolls to the newest output."),
                    systemImage: "arrow.down"
                ) {
                    following = true
                    withAnimation { position.scrollTo(edge: .bottom) }
                }
                .padding([.trailing, .bottom], Metrics.pageMargin)
                .accessibilityIdentifier("jobLog.jumpToEnd")
                .transition(.opacity)
            }
        }
        .task(id: window) {
            guard let window else { return }
            let read = await Self.read(window)
            log = read
        }
        .onChange(of: log) {
            if following { position.scrollTo(edge: .bottom) }
        }
    }

    private static func isAtEnd(_ geometry: ScrollGeometry) -> Bool {
        let bottom = geometry.contentOffset.y + geometry.containerSize.height - geometry.contentInsets.bottom
        return bottom >= geometry.contentSize.height - 24
    }

    /// Splits the window into lines off the main actor: a long log is half
    /// a megabyte.
    @concurrent private static func read(_ window: JobOutputWindow) async -> LoadedLog {
        LoadedLog(
            earlier: window.earlier?.lines ?? [],
            lines: window.lines,
            gapBytes: window.earlier.map { max(0, window.offsetBytes - $0.endBytes) } ?? 0)
    }
}

/// Wrapped continuations keep the original log line's identity for follow and paging.
private struct JobLogLineView: View, Equatable {
    let line: JobLogLine

    var body: some View {
        // A blank line is a space, so it keeps a line's height.
        Text(line.runs.isEmpty ? AttributedString(" ") : AttributedString(terminalLines: CollectionOfOne(line.runs)))
            .textStyle(.code)
            .foregroundStyle(Theme.ink)
            .fixedSize(horizontal: false, vertical: true)
            .logMargins()
            .accessibilityIdentifier("jobLog.line")
    }
}

/// The job's head, as a command's: its command, the intent it was started
/// with, and its state. The state's words are measured again each minute.
private struct JobLogHeader: View {
    let job: JobActivityJob?
    let jobId: String

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            let subject = jobLogSubject(job: job, jobId: jobId)
            let copyLabel = subject.isCommand
                ? LocalizedStringResource("Copy command", comment: "Menu item: copies a job's command.")
                : LocalizedStringResource("Copy job id", comment: "Menu item: copies the id of a job whose command is not known.")
            if let job {
                let intent = job.description.trimmingCharacters(in: .whitespacesAndNewlines)
                let reason = job.reason.trimmingCharacters(in: .whitespacesAndNewlines)
                EvidenceHead(
                    subject: subject.text, subjectCopyLabel: copyLabel,
                    intent: intent.isEmpty || intent == subject.text ? nil : intent,
                    state: JobState(job: job).words,
                    identifier: nil, subjectIdentifier: "jobLog.command")
                if shellJobState(job) != .running, !reason.isEmpty {
                    Text(verbatim: reason)
                        .textStyle(.supporting)
                        .foregroundStyle(Theme.inkSecondary)
                }
            } else {
                EvidenceHead(subject: subject.text, subjectCopyLabel: copyLabel, identifier: nil, subjectIdentifier: "jobLog.command")
            }
        }
        .padding(.horizontal, Metrics.pageMargin)
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("jobLog.header")
    }
}

/// A job's state in words: running and for how long, or how it ended. One
/// that ended as it should carries no mark.
private struct JobState {
    let job: JobActivityJob

    var words: EvidenceStateWords {
        switch shellJobState(job) {
        case .running: EvidenceStateWords(signal: .working, everyMinute: running(at:))
        case .failed: EvidenceStateWords(signal: .failed, word: failed)
        case .done: EvidenceStateWords(word: done)
        }
    }

    private func running(at now: Date) -> Text {
        // Whole minutes, because the line is redrawn once a minute.
        guard let started = job.startedDate, now.timeIntervalSince(started) >= 60,
            let minutes = elapsed((now.timeIntervalSince(started) / 60).rounded(.down) * 60)
        else {
            return Text("Running", comment: "Job log state: the job is running.")
        }
        return Text("Running for \(minutes)", comment: "Job log state: how long the job has run.")
    }

    private var failed: Text {
        if let code = job.exitCode, code != 0 {
            return Text("Exited with status \(code)", comment: "Job log state: the job failed. The variable is its exit status.")
        }
        return Text("Failed", comment: "Job log state: the job failed without an exit status.")
    }

    private var done: Text {
        let took = job.startedDate.flatMap { start in job.endedDate.flatMap { elapsed($0.timeIntervalSince(start)) } }
        switch (job.exitCode, took) {
        case (let code?, let took?):
            return Text("Exited with status \(code) after \(took)", comment: "Job log state: the job finished. The variables are its exit status and how long it ran.")
        case (let code?, nil):
            return Text("Exited with status \(code)", comment: "Job log state: the job finished. The variable is its exit status.")
        case (nil, let took?):
            return Text("Finished after \(took)", comment: "Job log state: the job finished. The variable is how long it ran.")
        case (nil, nil):
            return Text("Finished", comment: "Job log state: the job finished.")
        }
    }
}

/// Reads the output before what is loaded as soon as it comes on screen.
private struct EarlierOutputLoader: View {
    let output: JobOutputStore

    var body: some View {
        ProgressView()
            .controlSize(.small)
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget)
            .accessibilityLabel(Text("Loading earlier output", comment: "VoiceOver: the job log is reading older output."))
            .task { await output.loadOlder() }
    }
}

/// What the log says under its lines: that nothing has been written, that
/// the hub could not be read, while the app keeps trying.
private struct LogStatus: View {
    let output: JobOutputStore
    let job: JobActivityJob?
    let isEmpty: Bool

    var body: some View {
        Group {
            switch output.output {
            case .reading:
                EmptyView()
            case .failed:
                LogCaption(Text("Couldn't read this job's output", comment: "Job log: no output could be read yet. The app keeps trying."))
            case .read:
                if output.failure != nil {
                    LogCaption(Text("Couldn't reach the hub for newer output", comment: "Job log: the last reread failed; older output stays shown and the app keeps trying."))
                } else if isEmpty {
                    if job?.terminal == true {
                        LogCaption(Text("No output", comment: "Job log: the job printed nothing."))
                    } else {
                        LogCaption(Text("No output yet", comment: "Job log: the running job has printed nothing so far."))
                    }
                }
            }
        }
        .padding(.top, 12)
        .logMargins(inBlock: false)
    }
}

private struct LogCaption: View {
    let text: Text

    init(_ text: Text) {
        self.text = text
    }

    var body: some View {
        text
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
            .padding(.vertical, 8)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("jobLog.caption")
    }
}

extension View {
    /// Sets a stretch of the log between the page's margins: inside the
    /// block its output sits in, or on the page under the block.
    fileprivate func logMargins(inBlock: Bool = true) -> some View {
        modifier(LogMargins(inBlock: inBlock))
    }
}

private struct LogMargins: ViewModifier {
    let inBlock: Bool

    func body(content: Content) -> some View {
        if inBlock {
            content
                .padding(.horizontal, Space.m)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Theme.inset)
                .padding(.horizontal, Metrics.pageMargin)
        } else {
            content.padding(.horizontal, Metrics.pageMargin)
        }
    }
}

/// The rounded top or bottom of the block the log's output sits in. The
/// lines between are each a strip of the block, so the log stays lazy.
private struct LogBlockEdge: View {
    let edge: VerticalEdge

    var body: some View {
        let corners: RectangleCornerRadii = switch edge {
        case .top: RectangleCornerRadii(topLeading: Radius.block, topTrailing: Radius.block)
        case .bottom: RectangleCornerRadii(bottomLeading: Radius.block, bottomTrailing: Radius.block)
        }
        UnevenRoundedRectangle(cornerRadii: corners, style: .continuous)
            .fill(Theme.inset)
            // As tall as its corner, so the corner is drawn whole.
            .frame(height: Radius.block)
            .padding(.horizontal, Metrics.pageMargin)
            .accessibilityHidden(true)
    }
}

/// Copy in the job log's bar: the command, or the output loaded so far.
/// The output's text is made when it is copied, not each time more arrives.
private struct JobLogToolbar: ToolbarContent {
    let job: JobActivityJob?
    let output: JobOutputStore

    var body: some ToolbarContent {
        let command = job?.command.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let hasOutput = (output.window?.bytes.isEmpty == false) || output.window?.earlier != nil
        ToolbarItem(placement: .primaryAction) {
            Menu {
                if !command.isEmpty {
                    CopyMenuItem(LocalizedStringResource("Copy command", comment: "Menu item: copies a job's command."), text: command)
                }
                if hasOutput {
                    Button {
                        UIPasteboard.general.string = output.window.map(Self.text) ?? ""
                    } label: {
                        Label {
                            Text("Copy output", comment: "Menu item: copies the job output loaded so far.")
                        } icon: {
                            Image(systemName: "doc.on.doc")
                        }
                    }
                }
            } label: {
                Label {
                    Text("Copy", comment: "Toolbar menu on a job log: copies the command or the output.")
                } icon: {
                    Image(systemName: "doc.on.doc")
                }
            }
            .disabled(command.isEmpty && !hasOutput)
            .accessibilityIdentifier("jobLog.copy")
        }
    }

    /// The loaded output as plain text, its colors dropped.
    private static func text(of window: JobOutputWindow) -> String {
        let earlier = window.earlier.map { TerminalOutput(parsing: $0.text).plainText + "\n" } ?? ""
        return earlier + TerminalOutput(parsing: window.text).plainText
    }
}

private extension JobOutputStore {
    /// What is loaded, once anything is.
    var window: JobOutputWindow? {
        if case .read(let window) = output { window } else { nil }
    }
}
