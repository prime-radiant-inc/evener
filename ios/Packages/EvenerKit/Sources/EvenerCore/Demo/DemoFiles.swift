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
        "internal/deadletter/replay.go": """
            package deadletter

            func (r *Replayer) Replay(letter Letter) error {
            \treq, err := letter.Request()
            \tif err != nil {
            \t\treturn err
            \t}
            \treq.Header = letter.Header.Clone()
            \tr.signer.Sign(req, letter.Body, r.now())
            \treturn r.client.Do(req)
            }

            """,
        "README.md": "# Harbor\n\nHarbor dispatches outbound webhooks and retries failed deliveries.\n",
        "docs/retry-budget.md": "# Retry budget\n\nA receiver may retry up to 20 times per ten-minute window.\n",
        "docs/retry-flow.md": "# Retry flow\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\nA delivery that fails is tried again with a longer wait each time, until its endpoint's budget for the window is spent and the delivery goes to the dead letter queue instead.\n\n```mermaid\nflowchart TD\n    send[Send] --> ok{Delivered?}\n    ok -->|yes| done[Done]\n    ok -->|no| budget{Budget left?}\n    budget -->|yes| send\n    budget -->|no| dead[Dead letter]\n```\n",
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
