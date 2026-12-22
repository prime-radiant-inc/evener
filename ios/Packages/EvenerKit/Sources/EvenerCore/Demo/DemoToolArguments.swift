import Foundation

// Tool-call arguments, as the model writes them into a call's `argumentsJson`.
//
// These are the agent's tool schemas (agent/internal/tool/definitions.go,
// agent/schema/ask_user.go), not AppWire types: the wire carries them as an
// opaque JSON string, so AppWireTypes has no type for them. Each struct
// mirrors the Go schema it names, and only the members the demo uses.

/// Builds the `argumentsJson` of the demo's tool calls.
enum DemoToolArguments {
    /// read_file: definitions.go:94-105.
    static func readFile(_ path: String) -> String {
        json(ReadFile(filePath: path))
    }

    static func writeFile(_ path: String, content: String) -> String {
        json(["file_path": path, "content": content])
    }

    /// grep: definitions.go:693-723.
    static func grep(_ pattern: String, path: String, glob: String = "") -> String {
        json(Grep(pattern: pattern, path: path, globFilter: glob.isEmpty ? nil : glob))
    }

    /// list_dir: definitions.go:169-180.
    static func listDir(_ path: String) -> String {
        json(ListDir(path: path))
    }

    /// edit_file with one replacement: definitions.go:186-225.
    static func editFile(_ path: String, old: String, new: String) -> String {
        json(EditFile(filePath: path, edits: [EditFile.Edit(oldString: old, newString: new)]))
    }

    /// apply_patch with a v4a patch: definitions.go:744-756.
    static func applyPatch(_ patch: String) -> String {
        json(ApplyPatch(patch: patch))
    }

    /// shell: definitions.go:273-286 and ShellModeProperty (definitions.go:248-262).
    static func shell(_ command: String, background: Bool = false) -> String {
        json(Shell(command: command, mode: background ? "background" : nil))
    }

    /// web_fetch: definitions.go:761-772.
    static func webFetch(_ url: String, question: String) -> String {
        json(WebFetch(url: url, question: question))
    }

    /// delegate: definitions.go:378-436.
    static func delegate(name: String?, prompt: String) -> String {
        json(Delegate(prompt: prompt, name: name))
    }

    /// ask_user with one question: definitions.go:1253-1300,
    /// agent/schema/ask_user.go:11-27.
    static func askUser(_ question: DemoQuestion) -> String {
        json(AskUser(questions: [AskUser.Question(
            header: question.header, question: question.question,
            options: question.options.enumerated().map { index, label in
                AskUser.Option(label: label, description: index < question.details.count ? question.details[index] : "")
            },
            multiSelect: question.multiSelect ? true : nil)]))
    }

    private static func json(_ value: some Encodable) -> String {
        String(decoding: DemoWire.encode(value), as: UTF8.self)
    }

    private struct ReadFile: Encodable {
        let filePath: String
        enum CodingKeys: String, CodingKey { case filePath = "file_path" }
    }

    private struct Grep: Encodable {
        let pattern: String
        let path: String
        let globFilter: String?
        enum CodingKeys: String, CodingKey {
            case pattern, path
            case globFilter = "glob_filter"
        }
    }

    private struct ListDir: Encodable {
        let path: String
    }

    private struct EditFile: Encodable {
        struct Edit: Encodable {
            let oldString: String
            let newString: String
            enum CodingKeys: String, CodingKey {
                case oldString = "old_string"
                case newString = "new_string"
            }
        }

        let filePath: String
        let edits: [Edit]
        enum CodingKeys: String, CodingKey {
            case filePath = "file_path"
            case edits
        }
    }

    private struct ApplyPatch: Encodable {
        let patch: String
    }

    private struct Shell: Encodable {
        let command: String
        let mode: String?
    }

    private struct WebFetch: Encodable {
        let url: String
        let question: String
    }

    private struct Delegate: Encodable {
        let prompt: String
        let name: String?
    }

    private struct AskUser: Encodable {
        struct Option: Encodable {
            let label: String
            let description: String
        }

        struct Question: Encodable {
            let header: String
            let question: String
            let options: [Option]
            /// Left out unless set, as the model leaves it out.
            let multiSelect: Bool?

            enum CodingKeys: String, CodingKey {
                case header, question, options
                case multiSelect = "multi_select"
            }
        }

        let questions: [Question]
    }
}
