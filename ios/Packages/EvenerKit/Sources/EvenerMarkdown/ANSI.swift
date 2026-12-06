import Foundation

/// The sixteen standard terminal colors, by name, so a renderer maps them to
/// its theme instead of to fixed RGB.
public enum ANSINamedColor: Sendable, Hashable, CaseIterable {
    case black, red, green, yellow, blue, magenta, cyan, white
    case brightBlack, brightRed, brightGreen, brightYellow
    case brightBlue, brightMagenta, brightCyan, brightWhite
}

public enum ANSIColor: Sendable, Hashable {
    case named(ANSINamedColor)
    /// A 256-color palette entry above the first sixteen, or a truecolor value.
    case rgb(red: UInt8, green: UInt8, blue: UInt8)
}

public struct ANSIStyle: OptionSet, Sendable, Hashable {
    public let rawValue: UInt8
    public init(rawValue: UInt8) { self.rawValue = rawValue }

    public static let bold = ANSIStyle(rawValue: 1 << 0)
    public static let dim = ANSIStyle(rawValue: 1 << 1)
    public static let italic = ANSIStyle(rawValue: 1 << 2)
    public static let underline = ANSIStyle(rawValue: 1 << 3)
    /// Swap foreground and background; the renderer resolves the defaults.
    public static let inverse = ANSIStyle(rawValue: 1 << 4)
    public static let hidden = ANSIStyle(rawValue: 1 << 5)
    public static let strikethrough = ANSIStyle(rawValue: 1 << 6)
}

public enum ANSIForegroundAttribute: AttributedStringKey {
    public typealias Value = ANSIColor
    public static let name = "EvenerMarkdown.ANSIForeground"
}

public enum ANSIBackgroundAttribute: AttributedStringKey {
    public typealias Value = ANSIColor
    public static let name = "EvenerMarkdown.ANSIBackground"
}

public enum ANSIStyleAttribute: AttributedStringKey {
    public typealias Value = ANSIStyle
    public static let name = "EvenerMarkdown.ANSIStyle"
}

extension AttributeScopes {
    public struct ANSIAttributes: AttributeScope {
        public let ansiForeground: ANSIForegroundAttribute
        public let ansiBackground: ANSIBackgroundAttribute
        public let ansiStyle: ANSIStyleAttribute
    }

    public var ansi: ANSIAttributes.Type { ANSIAttributes.self }
}

extension AttributeDynamicLookup {
    public subscript<T: AttributedStringKey>(
        dynamicMember keyPath: KeyPath<AttributeScopes.ANSIAttributes, T>
    ) -> T { self[T.self] }
}

/// Terminal output read into styled text. SGR color and style sequences
/// become runs carrying the `ansi` attributes; every other escape sequence,
/// control string, and control character except tab and newline is removed.
/// Ported from `appwire-client/typescript/ansi.ts`.
public enum ANSI {
    public static func attributedString(_ text: String) -> AttributedString {
        var reader = Reader()
        for scalar in text.unicodeScalars {
            reader.consume(scalar)
        }
        reader.flush()
        return reader.output
    }

    private struct Graphics: Equatable {
        var style: ANSIStyle = []
        var foreground: ANSIColor?
        var background: ANSIColor?
    }

    private enum Control {
        case text
        case escape(intermediate: Bool)
        case csi(parameters: String, overflow: Bool)
        case osc(afterEscape: Bool)
        /// DCS, SOS, PM, and APC: consumed through the string terminator.
        case controlString(afterEscape: Bool)
    }

    /// Longer CSI parameter strings are dropped whole, as the reference does.
    private static let maxCSIParameters = 126

    private struct Reader {
        var output = AttributedString()
        var graphics = Graphics()
        var control = Control.text
        var pending = String.UnicodeScalarView()
        var pendingGraphics = Graphics()

        mutating func consume(_ scalar: Unicode.Scalar) {
            let value = scalar.value
            switch control {
            case .osc(let afterEscape), .controlString(let afterEscape):
                let isOSC = if case .osc = control { true } else { false }
                if (isOSC && value == 0x07) || value == 0x9c || (afterEscape && scalar == "\\") {
                    control = .text
                } else if isOSC {
                    control = .osc(afterEscape: value == 0x1b)
                } else {
                    control = .controlString(afterEscape: value == 0x1b)
                }

            case .escape(let intermediate):
                if !intermediate, scalar == "[" {
                    control = .csi(parameters: "", overflow: false)
                } else if !intermediate, scalar == "]" {
                    control = .osc(afterEscape: false)
                } else if !intermediate, "PX^_".unicodeScalars.contains(scalar) {
                    control = .controlString(afterEscape: false)
                } else if (0x20...0x2f).contains(value) {
                    control = .escape(intermediate: true)
                } else if (0x30...0x7e).contains(value) {
                    control = .text
                } else {
                    // Not part of an escape sequence: end it and read the scalar as text.
                    control = .text
                    consume(scalar)
                }

            case .csi(var parameters, let overflow):
                if value == 0x1b {
                    control = .escape(intermediate: false)
                } else if value == 0x18 || value == 0x1a {
                    control = .text
                } else if (0x40...0x7e).contains(value) {
                    if !overflow, scalar == "m", parameters.allSatisfy({ $0 == ";" || $0.isASCIIDigit }) {
                        applySGR(parameters)
                    }
                    control = .text
                } else if !isNonTextControl(value) {
                    if parameters.unicodeScalars.count < maxCSIParameters {
                        parameters.unicodeScalars.append(scalar)
                        control = .csi(parameters: parameters, overflow: false)
                    } else {
                        control = .csi(parameters: parameters, overflow: true)
                    }
                }

            case .text:
                switch value {
                case 0x1b: control = .escape(intermediate: false)
                case 0x9b: control = .csi(parameters: "", overflow: false)
                case 0x9d: control = .osc(afterEscape: false)
                case 0x90, 0x98, 0x9e, 0x9f: control = .controlString(afterEscape: false)
                default:
                    if !isNonTextControl(value) { emit(scalar) }
                }
            }
        }

        mutating func emit(_ scalar: Unicode.Scalar) {
            if graphics != pendingGraphics {
                flush()
                pendingGraphics = graphics
            }
            pending.append(scalar)
        }

        mutating func flush() {
            guard !pending.isEmpty else { return }
            var piece = AttributedString(String(pending))
            if !pendingGraphics.style.isEmpty { piece.ansiStyle = pendingGraphics.style }
            piece.ansiForeground = pendingGraphics.foreground
            piece.ansiBackground = pendingGraphics.background
            output.append(piece)
            pending = String.UnicodeScalarView()
        }

        mutating func applySGR(_ parameterText: String) {
            let raw = parameterText.split(separator: ";", omittingEmptySubsequences: false)
            // An empty parameter means 0. One too large for an Int matches no
            // code, so -1 stands in for it.
            let codes = raw.map { $0.isEmpty ? 0 : Int($0) ?? -1 }
            var index = 0
            while index < codes.count {
                let code = codes[index]
                defer { index += 1 }
                switch code {
                case 38, 48:
                    guard index + 1 < codes.count, codes[index + 1] == 2 || codes[index + 1] == 5 else { continue }
                    let truecolor = codes[index + 1] == 2
                    let length = truecolor ? 5 : 3
                    guard index + length <= codes.count else {
                        // Too few fields: skip the selector and let the rest be read.
                        index += 1
                        continue
                    }
                    let channelRange = (index + 2)..<(index + length)
                    let channelsPresent = raw[channelRange].allSatisfy { !$0.isEmpty }
                    let channels = codes[channelRange].compactMap { UInt8(exactly: $0) }
                    index += length - 1
                    guard channelsPresent, channels.count == channelRange.count else { continue }
                    let color =
                        truecolor
                        ? ANSIColor.rgb(red: channels[0], green: channels[1], blue: channels[2])
                        : paletteColor(channels[0])
                    if code == 38 { graphics.foreground = color } else { graphics.background = color }
                case 0: graphics = Graphics()
                case 1: graphics.style.insert(.bold)
                case 2: graphics.style.insert(.dim)
                case 3: graphics.style.insert(.italic)
                case 4: graphics.style.insert(.underline)
                case 7: graphics.style.insert(.inverse)
                case 8: graphics.style.insert(.hidden)
                case 9: graphics.style.insert(.strikethrough)
                case 21: graphics.style.remove(.bold)
                case 22: graphics.style.subtract([.bold, .dim])
                case 23: graphics.style.remove(.italic)
                case 24: graphics.style.remove(.underline)
                case 27: graphics.style.remove(.inverse)
                case 28: graphics.style.remove(.hidden)
                case 29: graphics.style.remove(.strikethrough)
                case 30...37: graphics.foreground = .named(ANSINamedColor.allCases[code - 30])
                case 39: graphics.foreground = nil
                case 40...47: graphics.background = .named(ANSINamedColor.allCases[code - 40])
                case 49: graphics.background = nil
                case 90...97: graphics.foreground = .named(ANSINamedColor.allCases[code - 90 + 8])
                case 100...107: graphics.background = .named(ANSINamedColor.allCases[code - 100 + 8])
                default: break
                }
            }
        }
    }

    /// The xterm 256-color palette: sixteen named colors, a 6x6x6 cube, and a gray ramp.
    private static func paletteColor(_ index: UInt8) -> ANSIColor {
        if index < 16 { return .named(ANSINamedColor.allCases[Int(index)]) }
        if index < 232 {
            let levels: [UInt8] = [0, 95, 135, 175, 215, 255]
            let offset = Int(index) - 16
            return .rgb(red: levels[offset / 36], green: levels[(offset % 36) / 6], blue: levels[offset % 6])
        }
        let gray = UInt8(8 + (Int(index) - 232) * 10)
        return .rgb(red: gray, green: gray, blue: gray)
    }

    /// C0 and C1 controls other than tab, newline, and ESC, which the reader
    /// handles itself, plus DEL.
    private static func isNonTextControl(_ value: UInt32) -> Bool {
        switch value {
        case 0x00...0x08, 0x0b...0x1a, 0x1c...0x1f, 0x7f...0x9f: true
        default: false
        }
    }
}
