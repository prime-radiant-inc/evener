import Foundation

/// What to call a session when several sources name it.
enum SessionTitle {
    /// Whether title is the hub's stand-in for a session that has neither a
    /// name nor a first message: the word and the end of its id
    /// (hubcore.ShortID).
    static func isStandIn(_ title: String) -> Bool {
        title.wholeMatch(of: /session [0-9A-Za-z]{6}/) != nil
    }

    /// The title from the names the sources give, best source first. A
    /// stand-in counts only while no source knows better, so a source that was
    /// read before the session had a name does not hide the title another one
    /// has. A person can choose a name of that form too; every source then
    /// gives it.
    static func best(_ names: String?...) -> String {
        let known = names.compactMap { $0?.nonEmpty }
        return known.first { !isStandIn($0) } ?? known.first ?? ""
    }
}
