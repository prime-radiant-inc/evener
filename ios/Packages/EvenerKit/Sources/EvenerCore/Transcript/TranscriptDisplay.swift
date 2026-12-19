import AppWireTypes

/// The projection, disclosure, and advanced options travel together through
/// the timeline cache, so a category change refreshes an already-open session.
public typealias TranscriptVerbosity = TranscriptDisplayConfig

public extension TranscriptDisplayConfig {
    static func preset(_ level: TranscriptLevel) -> Self {
        Self(version: 1, content: TranscriptDisplayContent(kind: .preset, level: level),
             advanced: TranscriptDisplayAdvanced(hookExits: .noneValue))
    }

    static let chat = preset(.chat), intent = preset(.intent), tools = preset(.tools)
    static let activity = preset(.activity), full = preset(.full)
    static let allCases: [Self] = [.chat, .intent, .tools, .activity, .full]

    var rawValue: String { content.kind == .custom ? content.kind.rawValue : content.level.rawValue }
    var chatOnly: Bool { content.kind == .preset && content.level == .chat }
    var vector: TranscriptDisplayCustomContent {
        if let custom = content.custom, content.kind == .custom { return custom }
        let level = content.level
        return TranscriptDisplayCustomContent(toolIntent: true, toolCalls: [.tools, .activity, .full].contains(level),
            reasoning: level == .full, expandByDefault: [.activity, .full].contains(level),
            thinkingOpenByDefault: level == .full)
    }
    var expandsTools: Bool { vector.expandByDefault }
    /// The named Intent preset, not a Custom choice that matches it.
    var isIntentPreset: Bool { content.kind == .preset && content.level == .intent }
    /// Chat and Intent show no clock between two turns whose work meets.
    var hidesClockBetweenWork: Bool { chatOnly || isIntentPreset }
    /// Chat and Intent list a stretch's members with no clock of their own,
    /// under the count line's; elsewhere each member keeps its own.
    var membersShareTheCountLinesClock: Bool { chatOnly || isIntentPreset }
    /// An action group arrives closed at Chat and open at every other level.
    var actionGroupOpensByDefault: Bool { !chatOnly }
    /// A call's own detail starts open only where tools expand by default.
    var stepDetailsOpenByDefault: Bool { expandsTools }
    var showsInformational: Bool {
        let v = vector
        return v.toolIntent && v.toolCalls && v.reasoning && v.expandByDefault
    }
    var valid: Bool {
        version == 1 && TranscriptHookExitDetail.allKnown.contains(advanced.hookExits)
            && (content.kind == .preset && TranscriptLevel.allKnown.contains(content.level)
                || content.kind == .custom && content.custom != nil)
    }
}
