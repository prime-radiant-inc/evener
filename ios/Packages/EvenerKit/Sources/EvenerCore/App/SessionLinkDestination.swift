import EvenerMarkdown
import Foundation

/// What a tap on a link in a session opens. The session's link handler acts
/// on it and every mark that says where a link goes reads it, so they agree.
/// A link that opens nothing has no destination.
public enum SessionLinkDestination: Equatable, Sendable {
    /// An address the system opens in another app.
    case outside
    /// A job, task, agent, watch or session of Evener.
    case entity(SessionEntityLink)
    /// A document in one of the session's directories.
    case file(WorkingFile)

    public init?(_ url: URL, model: ThreadModel?) {
        if MarkdownLinks.isExternal(url) {
            self = .outside
        } else if let link = SessionEntityLink(url.absoluteString) {
            self = .entity(link)
        } else if let model, let file = WorkingFile(url: url, model: model) {
            self = .file(file)
        } else {
            return nil
        }
    }
}
