import AppWireTypes
import Foundation

extension DemoWorld {
    /// The session `-session local:02wMz5TxvEMoJEDTDGOTil` opens. Its id and
    /// its job's id have the shape a real hub gives them (the job id carries
    /// its owner), which is what lets a reply's bare job id become a link.
    static let replyLinksSessionID = "02wMz5TxvEMoJEDTDGOTil"

    /// harbor: replies that mention a known job by its id, and code spans that
    /// look like paths next to ones that are files.
    func addReplyLinksConversation() {
        let title = "Watch the ticker job"
        let project = DemoProjects.harbor
        let session = DemoSession(id: Self.replyLinksSessionID, title: title, project: project,
                                  model: Self.models[0], status: .idle, createdAt: nowMs - 30 * 60_000)
        sessions[session.id] = session

        let intent = "40-second ticker printing every 5s, then DONE"
        let command = "for i in $(seq 1 8); do date; sleep 5; done; echo DONE"
        let output = "Fri Dec 11 15:00:00\nFri Dec 11 15:00:05\nDONE\n"
        let jobID = "job_\(session.id)_000000000123"
        let started = nowMs - 20 * 60_000
        let row = JobActivityJob(
            jobId: jobID, ownerSessionId: session.id, ownerRef: session.ref, transcriptRef: "job:\(jobID)",
            type: "shell", status: JobStatus.completed.rawValue, outcome: "success", terminal: true,
            background: true, hasOutput: true, description: intent, command: command,
            startedAt: DemoTime.rfc3339Seconds(started), endedAt: DemoTime.rfc3339Seconds(started + 40_000),
            exitCode: 0, outputBytes: output.utf8.count, lastOutputAt: DemoTime.rfc3339Seconds(started + 40_000))
        let job = DemoJob(row: row, intent: intent, lines: [], startsAt: .zero, lineInterval: .seconds(3), exitCode: 0)
        job.output = output
        session.jobs.append(job)

        addHistory(session, [
            exchange("Is the ticker still going?", [],
                     answer: "It finished. The ticker is running as \(jobID) and printed DONE after 40 seconds."),
            exchange("Which model wrote this, and where are the notes?", [],
                     answer: """
                     I used `lunaroute/deepseek-4.1-flash`, which is a model name and not a file. \
                     The retry numbers are in `docs/retry-budget.md` and the overview is in `README.md`.
                     """),
        ])
        markSeen(session)
    }
}
