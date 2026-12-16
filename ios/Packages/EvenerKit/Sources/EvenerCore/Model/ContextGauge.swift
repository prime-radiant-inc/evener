import Foundation

/// The session's context fullness for status indicators. When the session has
/// a compaction threshold, pressure measures against that ceiling; otherwise
/// against the model's context window.
public struct ContextGauge: Equatable, Sendable {
    public enum Tone: Equatable, Sendable {
        case neutral
        case attention
        case danger
    }

    public let used: Int
    public let ceiling: Int
    public let pressure: Double
    public let remaining: Int
    public let hasCustomThreshold: Bool

    public init(model: ThreadModel) {
        used = model.contextUsed
        hasCustomThreshold = model.compactionThreshold > 0
        ceiling = hasCustomThreshold ? model.compactionThreshold : model.contextWindow
        if hasCustomThreshold {
            pressure = Double(model.contextUsed) / Double(ceiling)
        } else if model.contextPressure != 0 {
            pressure = model.contextPressure
        } else if model.contextWindow > 0 {
            pressure = Double(model.contextUsed) / Double(model.contextWindow)
        } else {
            pressure = 0
        }
        remaining = max(0, ceiling - model.contextUsed)
    }

    public var percent: Int {
        Int((pressure * 100).rounded())
    }

    public var tone: Tone {
        if pressure >= 0.95 { return .danger }
        if pressure >= 0.8 { return .attention }
        return .neutral
    }
}
