import AppWireTypes
import EvenerCore
import SwiftUI

/// The words New session says about what the launch store knows. The store
/// holds facts and kinds; these turn them into sentences.
enum LaunchWords {
    /// An access mode's name. A mode this build does not know shows as the
    /// hub spelled it.
    static func title(_ mode: AccessMode) -> Text {
        switch mode {
        case .off: Text("Full access", comment: "Access mode: no sandbox.")
        case .workspaceWrite: Text("Write in project", comment: "Access mode: writes only in the project.")
        case .readOnly: Text("Read only", comment: "Access mode: writes nothing.")
        case .restricted: Text("Project only", comment: "Access mode: reads and writes only in the project.")
        default: Text(verbatim: mode.rawValue)
        }
    }

    /// What an access mode lets the agent do; nil for a mode this build does
    /// not know.
    static func detail(_ mode: AccessMode) -> Text? {
        switch mode {
        case .off: Text("Reads and writes anywhere on the computer.", comment: "What the Full access mode allows.")
        case .workspaceWrite:
            Text("Writes only in the project. Reads anywhere except secrets.",
                 comment: "What the Write in project access mode allows.")
        case .readOnly:
            Text("Writes nothing. Reads anywhere except secrets.", comment: "What the Read only access mode allows.")
        case .restricted:
            Text("Reads and writes only in the project.", comment: "What the Project only access mode allows.")
        default: nil
        }
    }

    /// An effort level as the hub names it, in sentence case.
    static func effort(_ level: String) -> Text {
        Text(verbatim: level.prefix(1).uppercased() + level.dropFirst())
    }

    /// A model's name: the hub's display name, else its id.
    static func modelName(_ model: ModelDescriptor) -> String {
        model.displayName.isEmpty ? model.model : model.displayName
    }

    /// A model's name as it is written in a row.
    static func model(_ model: ModelDescriptor) -> Text {
        Text(verbatim: modelName(model))
    }

    /// The hub's own default, for a row the person has left alone.
    static var hubDefault: Text {
        Text("Hub default", comment: "Value of a New session row left to the hub's default.")
    }
}
