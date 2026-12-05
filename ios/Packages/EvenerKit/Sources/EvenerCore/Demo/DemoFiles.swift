import Foundation

extension DemoWorld {
    /// The working tree shown alongside the retry-budget session's recorded edits.
    static let harborFiles = [
        "internal/dispatch/retry.go": """
            package dispatch

            import "time"

            func (s *Scheduler) ScheduleRetry(d Delivery) error {
                if d.Attempt >= s.maxAttempts || !s.budget.Allow(d.EndpointID, time.Now()) {
                    return s.deadLetters.Put(d)
                }
                delay := backoff.Next(d.Attempt)
                return s.queue.EnqueueAt(d.Next(), time.Now().Add(delay))
            }

            """,
        "README.md": "# Harbor\n\nHarbor dispatches outbound webhooks and retries failed deliveries.\n",
        "docs/retry-budget.md": "# Retry budget\n\nA receiver may retry up to 20 times per ten-minute window.\n",
        "go.mod": "module harbor\n",
        "go.sum": "",
        ".editorconfig": "root = true\n\n[*]\ncharset = utf-8\n",
        "internal/webhook/dispatcher.go": "package webhook\n",
        "internal/webhook/dispatcher_test.go": "package webhook\n",
        "config/mcp.json": "{\"mcpServers\":{}}\n",
    ]

    func workingFile(_ path: String, in session: DemoSession) -> Data? {
        let prefix = session.cwd + "/"
        guard session.cwd == DemoProjects.harbor.workingDir, path.hasPrefix(prefix),
              let text = Self.harborFiles[String(path.dropFirst(prefix.count))] else { return nil }
        return Data(text.utf8)
    }
}
