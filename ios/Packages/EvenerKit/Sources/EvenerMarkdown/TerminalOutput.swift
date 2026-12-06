import Foundation

/// How a run of terminal output is shown, in the app's own terms.
///
/// The interface is ink on paper with three signal hues and no others, so a
/// terminal's colors fold into those. Red, green, and yellow keep their
/// hue, because in output they mean what the signals mean: failed, passed,
/// warning. Every other color becomes a weight of ink. The renderer gives
/// each case its color for the appearance in use.
public struct TerminalStyle: Sendable, Hashable {
    public enum Hue: Sendable, Hashable {
        case red, green, amber
    }

    public enum Ink: Sendable, Hashable {
        case primary, secondary, tertiary
        case hue(Hue)
        /// Text on an ink ground.
        case onInk
    }

    public enum Ground: Sendable, Hashable {
        /// A faint wash of ink, for a background color the app has no hue for.
        case wash
        /// Solid ink, for inverse video.
        case ink
        /// A hue's quiet tint. Text on it is that hue's ink.
        case tint(Hue)
    }

    public var ink: Ink
    public var ground: Ground?
    public var isBold: Bool
    public var isItalic: Bool
    public var isUnderlined: Bool
    public var isStruckThrough: Bool
    /// Concealed text: it takes its room and shows nothing.
    public var isHidden: Bool

    public init(
        ink: Ink = .primary,
        ground: Ground? = nil,
        isBold: Bool = false,
        isItalic: Bool = false,
        isUnderlined: Bool = false,
        isStruckThrough: Bool = false,
        isHidden: Bool = false
    ) {
        self.ink = ink
        self.ground = ground
        self.isBold = isBold
        self.isItalic = isItalic
        self.isUnderlined = isUnderlined
        self.isStruckThrough = isStruckThrough
        self.isHidden = isHidden
    }

    /// The style for a terminal's colors and attributes.
    public init(foreground: ANSIColor?, background: ANSIColor?, style: ANSIStyle) {
        self.init(
            isBold: style.contains(.bold),
            isItalic: style.contains(.italic),
            isUnderlined: style.contains(.underline),
            isStruckThrough: style.contains(.strikethrough),
            isHidden: style.contains(.hidden)
        )
        if style.contains(.inverse) {
            // The text's color becomes the ground. A hue makes a tint; ink
            // of any other weight makes the solid bar inverse video is for.
            if case .hue(let hue) = Self.ink(for: foreground ?? .named(.white)) {
                ink = .hue(hue)
                ground = .tint(hue)
            } else {
                ink = .onInk
                ground = .ink
            }
            return
        }

        ink = foreground.map(Self.ink(for:)) ?? .primary
        if style.contains(.dim) {
            switch ink {
            case .primary: ink = .secondary
            case .secondary: ink = .tertiary
            default: break
            }
        }
        guard let background else { return }
        if case .hue(let hue) = Self.ink(for: background) {
            ground = .tint(hue)
            // Black or white text on a color is a badge. On the tint, the
            // hue's own ink is what stays readable.
            if case .hue = ink {} else { ink = .hue(hue) }
        } else {
            ground = .wash
        }
    }

    private static func ink(for color: ANSIColor) -> Ink {
        switch color {
        case .named(let name):
            switch name {
            case .red, .brightRed: .hue(.red)
            case .green, .brightGreen: .hue(.green)
            case .yellow, .brightYellow: .hue(.amber)
            case .blue, .magenta, .cyan, .brightBlue, .brightMagenta, .brightCyan: .secondary
            // Bright black is what tools use for text they want out of the way.
            case .brightBlack: .tertiary
            case .black, .white, .brightWhite: .primary
            }
        case .rgb(let red, let green, let blue):
            ink(red: Double(red) / 255, green: Double(green) / 255, blue: Double(blue) / 255)
        }
    }

    private static func ink(red: Double, green: Double, blue: Double) -> Ink {
        let brightest = max(red, green, blue)
        let chroma = brightest - min(red, green, blue)
        guard brightest > 0, chroma / brightest >= 0.25 else {
            // A gray. Terminal output is written for a dark ground, where
            // light gray is plain text and dark gray is dim.
            return brightest >= 0.66 ? .primary : brightest >= 0.33 ? .secondary : .tertiary
        }
        var hue: Double
        if brightest == red {
            hue = (green - blue) / chroma
        } else if brightest == green {
            hue = 2 + (blue - red) / chroma
        } else {
            hue = 4 + (red - green) / chroma
        }
        hue = (hue * 60).truncatingRemainder(dividingBy: 360)
        if hue < 0 { hue += 360 }
        switch hue {
        case ..<20, 345...: return .hue(.red)
        case ..<70: return .hue(.amber)
        case ..<170: return .hue(.green)
        default: return .secondary
        }
    }
}

/// Terminal output read into lines of styled runs, ready to lay out.
///
/// Reading it is linear in the output and safe on any thread, so a long log
/// is prepared away from the main actor and a renderer builds only the
/// lines it shows.
public struct TerminalOutput: Sendable, Equatable {
    public struct Run: Sendable, Equatable {
        public var text: String
        public var style: TerminalStyle

        public init(text: String, style: TerminalStyle) {
            self.text = text
            self.style = style
        }
    }

    /// The output's lines. A final line terminator does not start a line.
    public var lines: [[Run]]

    public init(lines: [[Run]]) {
        self.lines = lines
    }

    /// Reads raw output, with its escape sequences (see `ANSI`).
    public init(parsing text: String) {
        let styled = ANSI.attributedString(text)
        var lines: [[Run]] = []
        var current: [Run] = []
        for run in styled.runs {
            let style = TerminalStyle(
                foreground: run.ansiForeground,
                background: run.ansiBackground,
                style: run.ansiStyle ?? []
            )
            let pieces = String(styled[run.range].characters).split(separator: "\n", omittingEmptySubsequences: false)
            for (offset, piece) in pieces.enumerated() {
                if offset > 0 {
                    lines.append(current)
                    current = []
                }
                if !piece.isEmpty { current.append(Run(text: String(piece), style: style)) }
            }
        }
        // What follows the last terminator is a line only if it has text.
        if !current.isEmpty { lines.append(current) }
        self.lines = lines
    }

    /// The output as text, for copying.
    public var plainText: String {
        lines.map { $0.map(\.text).joined() }.joined(separator: "\n")
    }
}
