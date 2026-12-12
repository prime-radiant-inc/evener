import AppWireTypes
import Foundation

/// A model as a start names it: its provider and its id.
public struct LaunchModelChoice: Codable, Hashable, Sendable {
    public var provider: String
    public var model: String

    public init(provider: String, model: String) {
        self.provider = provider
        self.model = model
    }

    public init(_ descriptor: ModelDescriptor) {
        self.init(provider: descriptor.provider, model: descriptor.model)
    }

    func names(_ descriptor: ModelDescriptor) -> Bool {
        descriptor.provider == provider && descriptor.model == model
    }
}

/// Where a new session runs and how: what the form's rows hold, what the
/// newest start used, and what a host change moves.
public struct LaunchSetup: Codable, Hashable, Sendable {
    /// `LaunchHost.local` or a host's name.
    public var host: String
    public var cwd: String
    /// Nil is the hub's default model.
    public var model: LaunchModelChoice?
    /// Empty is the model's own default effort.
    public var effort: String
    /// The access mode chosen for this start (the launch override's
    /// `sandbox`); nil leaves it to the hub's default.
    public var accessMode: AccessMode?

    public init(host: String, cwd: String, model: LaunchModelChoice?, effort: String, accessMode: AccessMode?) {
        self.host = host
        self.cwd = cwd
        self.model = model
        self.effort = effort
        self.accessMode = accessMode
    }
}

/// A sandbox mode as the hub names it. The four the form offers are known;
/// any other value is kept as the hub spelled it.
public struct AccessMode: RawRepresentable, Codable, Hashable, Sendable {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }

    /// No sandbox: reads and writes anywhere. The hub's own fallback.
    public static let off = AccessMode(rawValue: "off")
    /// Writes only in the project; reads anywhere but secrets.
    public static let workspaceWrite = AccessMode(rawValue: "workspace-write")
    /// Writes nothing; reads anywhere but secrets.
    public static let readOnly = AccessMode(rawValue: "read-only")
    /// Reads and writes only in the project.
    public static let restricted = AccessMode(rawValue: "restricted")

    /// The modes the form offers, in the order it offers them.
    public static let offered: [AccessMode] = [.off, .workspaceWrite, .readOnly, .restricted]

    /// The mode a start runs with: its own choice, else the hub's default
    /// for the project (`sandbox` of the resolved launch settings), else off.
    public static func effective(chosen: AccessMode?, hubDefault: String?) -> AccessMode {
        if let chosen, !chosen.rawValue.isEmpty { return chosen }
        if let hubDefault, !hubDefault.isEmpty { return AccessMode(rawValue: hubDefault) }
        return .off
    }

    /// The mode the form can name: the person's choice, else the hub's
    /// default once the hub has said it. Nil while the default is unknown,
    /// because off, the fallback, is the least safe guess.
    public static func known(chosen: AccessMode?, hubDefaults: LaunchConfigLayer?) -> AccessMode? {
        let hasChoice = !(chosen?.rawValue.isEmpty ?? true)
        guard hasChoice || hubDefaults != nil else { return nil }
        return effective(chosen: chosen, hubDefault: hubDefaults?.sandbox)
    }
}

/// What moved when the host changed, for the line under the Host row.
public enum HostMoveNote: Hashable, Sendable {
    /// The project is not on the new host, which has no recent project to
    /// move to. `project` is the old project's name.
    case projectMissing(project: String)
    /// The project is not on the new host, so it moved to the host's most
    /// recent one. Two folders of one name are told apart by the shortest
    /// ends of their paths that differ.
    case projectChanged(from: String, to: String)
}

/// Where the project goes when the host changes.
public struct HostMove: Hashable, Sendable {
    public var cwd: String
    public var note: HostMoveNote?

    /// The project stays when the new host has it, else moves to that host's
    /// most recent project and says so. With no project chosen yet, it
    /// quietly takes that recent project.
    public static func toHost(cwd: String, projectExists: Bool, recentOnHost: [String]) -> HostMove {
        let recent = recentOnHost.first
        if cwd.isEmpty { return HostMove(cwd: recent ?? "", note: nil) }
        if projectExists { return HostMove(cwd: cwd, note: nil) }
        let name = FolderPaths.projectName(cwd)
        guard let recent else { return HostMove(cwd: "", note: .projectMissing(project: name)) }
        let (from, to) = name == FolderPaths.projectName(recent)
            ? distinctTails(cwd, recent)
            : (name, FolderPaths.projectName(recent))
        return HostMove(cwd: recent, note: .projectChanged(from: from, to: to))
    }

    /// The shortest ends of two paths that differ ("work/evener" and
    /// "oss/evener"), compared by folder; a path that runs out first is
    /// given whole.
    static func distinctTails(_ a: String, _ b: String) -> (String, String) {
        let left = a.split(separator: "/").map(String.init)
        let right = b.split(separator: "/").map(String.init)
        func tail(_ segments: [String], _ whole: String, _ count: Int) -> String {
            count >= segments.count ? whole : segments.suffix(count).joined(separator: "/")
        }
        for count in 1...max(left.count, right.count, 1) {
            if left.suffix(count) != right.suffix(count) {
                return (tail(left, a, count), tail(right, b, count))
            }
        }
        return (a, b)
    }
}
