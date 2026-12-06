import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/composerInput.ts (buildComposerInput,
// canonicalSkillNames, mergeDraftText), attachmentMarkers.ts,
// attachmentLimits.ts, and mobile-native/src/nativeImagePicker.ts (the encode
// decision). Left out: skill and command mention offsets (the composer here
// has no slash completion yet), dehydrated input (the outbox keeps the bytes
// in its payload, as native's does), and the quote-reply formatter.

/// What a staged attachment is: an image the model sees, or a file carried as
/// bytes.
public enum AttachmentKind: String, Codable, Hashable, Sendable {
    case image
    case file

    var inputType: String {
        switch self {
        case .image: InputItemTypeValue.image
        case .file: InputItemTypeValue.file
        }
    }
}

/// One staged attachment, ready to send. `marker` is the number of its
/// `[image N]` or `[file N]` anchor in the composer's text: a stable id from
/// an increment-only counter, never an array position.
public struct ComposerAttachment: Codable, Hashable, Sendable, Identifiable {
    public var marker: Int
    public var kind: AttachmentKind
    public var mediaType: String
    public var data: Data
    public var name: String?

    public var id: Int { marker }

    public init(marker: Int, kind: AttachmentKind, mediaType: String, data: Data, name: String? = nil) {
        self.marker = marker
        self.kind = kind
        self.mediaType = mediaType
        self.data = data
        self.name = name
    }

    /// The anchor the composer's text carries for this attachment.
    public var markerText: String { "[\(kind.rawValue) \(marker)]" }
}

public enum ComposerInput {
    /// Rewrite original anchors in one pass so that a newly assigned marker
    /// cannot match another attachment's old number.
    static func remapMarkers(in text: String, using replacements: [String: String]) -> String {
        text.replacing(/\[(image|file) (\d+)\]/) { match in
            Int(match.output.2).flatMap { replacements["\(match.output.1):\($0)"] } ?? String(match.output.0)
        }
    }

    /// The wire input for a send, steer, queue or drain, in the order the hub
    /// expects: the text (when it has any non-space), each attachment, each
    /// skill, each command. Attachment anchors in the text become prose at
    /// this boundary and only here.
    public static func build(
        text: String,
        attachments: [ComposerAttachment] = [],
        skillNames: [String] = [],
        commandNames: [String] = [],
        catalog: [CatalogSelection] = [],
        mentions: [InputMention] = [],
        attachmentAnchors: [ComposerAttachmentAnchor]? = nil
    ) -> [InputItem] {
        let translated = translateAttachmentMarkers(text, attachments: attachments, anchors: attachmentAnchors)
        var input: [InputItem] = []
        if !translated.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            let positions = mentions.compactMap { mention -> InputMention? in
                guard let selection = CatalogSelection(mention), catalog.contains(selection),
                      let range = mention.range(in: text) else { return nil }
                let prefix = String(text[..<range.lowerBound])
                let offset = translateAttachmentMarkers(prefix, attachments: attachments, anchors: attachmentAnchors).utf16.count
                return mention.shifted(by: offset - mention.offset)
            }
            input.append(InputItem(type: InputItemTypeValue.text, text: translated, mentions: positions))
        }
        for attachment in attachments {
            input.append(attachmentItem(attachment))
        }
        let selectedSkills = catalog.compactMap { if case .skill(let name) = $0 { name } else { nil as String? } }
        let selectedCommands = catalog.compactMap { if case .command(let name) = $0 { name } else { nil as String? } }
        for name in canonicalNames(skillNames + selectedSkills) {
            input.append(InputItem(type: InputItemTypeValue.skill, name: name))
        }
        for name in canonicalNames(commandNames + selectedCommands) {
            input.append(InputItem(type: InputItemTypeValue.command, name: name))
        }
        return input
    }

    private static func attachmentItem(_ attachment: ComposerAttachment) -> InputItem {
        var name = attachment.name ?? ""
        if attachment.kind == .file {
            let trimmed = name.trimmingCharacters(in: .whitespacesAndNewlines)
            name = trimmed.isEmpty ? "file" : trimmed
        }
        return InputItem(
            type: attachment.kind.inputType,
            mediaType: attachment.mediaType,
            data: attachment.data,
            name: name,
            metadata: [InputItemTypeValue.markerMetadataKey: String(attachment.marker)]
        )
    }

    /// Skill or command names trimmed, empties dropped, repeats collapsed,
    /// first-seen order kept. The hub refuses an empty name and a repeat
    /// sends the same selection twice.
    public static func canonicalNames(_ names: [String]) -> [String] {
        var out: [String] = []
        for raw in names {
            let name = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            if name.isEmpty || out.contains(name) { continue }
            out.append(name)
        }
        return out
    }

    /// Turns each `[image N]` or `[file N]` anchor whose attachment is staged
    /// into `(attached image N: name)`, matched by kind and marker number. An
    /// anchor with no staged attachment stays verbatim: prose naming an
    /// attachment that is not there would invent one. Text with no anchors
    /// comes back byte for byte.
    public static func translateAttachmentMarkers(_ text: String, attachments: [ComposerAttachment],
                                                   anchors: [ComposerAttachmentAnchor]? = nil) -> String {
        if let anchors {
            return replacingAttachmentAnchors(in: text, anchors: anchors, attachments: attachments, with: attachmentReference)
        }
        var staged: [String: ComposerAttachment] = [:]
        for attachment in attachments {
            staged["\(attachment.kind.rawValue):\(attachment.marker)"] = attachment
        }
        let pattern = /\[(image|file) (\d+)\]/
        return text.replacing(pattern) { match in
            let kind = String(match.output.1)
            guard let marker = Int(match.output.2),
                let attachment = staged["\(kind):\(marker)"]
            else { return String(match.output.0) }
            return attachmentReference(attachment)
        }
    }

    static func replacingAttachmentAnchors(in text: String, anchors: [ComposerAttachmentAnchor],
                                           attachments: [ComposerAttachment],
                                           with replacement: (ComposerAttachment) -> String?) -> String {
        var translated = text
        for anchor in anchors.sorted(by: { $0.offset > $1.offset }) {
            guard let attachment = attachments.first(where: { $0.marker == anchor.marker }),
                  let range = anchor.range(in: translated, attachment: attachment),
                  let replacement = replacement(attachment) else { continue }
            translated.replaceSubrange(range, with: replacement)
        }
        return translated
    }

    private static func attachmentReference(_ attachment: ComposerAttachment) -> String {
        let label = "attached \(attachment.kind.rawValue) \(attachment.marker)"
        if let name = attachment.name, !name.isEmpty { return "(\(label): \(name))" }
        return "(\(label))"
    }

    /// Text going back into a draft: after exactly one blank line, with the
    /// draft's trailing whitespace dropped, or in place of a blank draft.
    public static func mergeDraftText(_ existing: String, adding addition: String) -> String {
        if existing.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return addition }
        var trimmed = existing
        while let last = trimmed.last, last.isWhitespace { trimmed.removeLast() }
        return trimmed + "\n\n" + addition
    }

    /// Whether the input carries an attachment of `kind`.
    public static func carries(_ kind: AttachmentKind, in input: [InputItem]) -> Bool {
        input.contains { $0.type == kind.inputType }
    }
}

// MARK: Limits

/// Why an attachment cannot be staged or sent, for the view to put in words.
public enum AttachmentRejection: Hashable, Sendable {
    case tooMany
    case tooLarge
    case totalFileTooLarge
    case totalTooLarge
}

/// The limits every composer shares (attachmentLimits.ts).
public enum AttachmentLimits {
    public static let maxAttachments = 8
    public static let maxImageBytes = 8 * 1024 * 1024
    public static let maxFileBytes = 20 * 1024 * 1024
    public static let maxTotalFileBytes = 20 * 1024 * 1024
    public static let maxTotalAttachmentBytes = 64 * 1024 * 1024
    /// A source image larger than this is not decoded; it goes as a file.
    public static let maxImageSourceBytes = 25 * 1024 * 1024
    public static let maxSourcePixels = 8064 * 6048
    public static let maxImageLongEdge = 2048
    public static let jpegQuality = 0.85

    static let rasterImageMediaTypes: Set<String> = ["image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp"]

    /// Whether a media type is a raster image the composer can scale and send
    /// inline.
    public static func isRasterImage(mediaType: String) -> Bool {
        rasterImageMediaTypes.contains(mediaType.trimmingCharacters(in: .whitespacesAndNewlines).lowercased())
    }

    /// The kind a picked file starts as: a raster within the decode bound is
    /// an image, everything else a file.
    public static func classify(mediaType: String, byteCount: Int) -> AttachmentKind {
        isRasterImage(mediaType: mediaType) && byteCount <= maxImageSourceBytes ? .image : .file
    }

    private static func sizeLimit(_ kind: AttachmentKind) -> Int {
        kind == .file ? maxFileBytes : maxImageBytes
    }

    /// The check a pick faces before it is staged: the count already
    /// reserved, then, for a file, its own cap and the running budgets. An
    /// image is measured later, after it is scaled.
    public static func admissionRejection(
        mediaType: String,
        byteCount: Int,
        reservedCount: Int,
        stagedFileBytes: Int = 0,
        stagedTotalBytes: Int = 0
    ) -> AttachmentRejection? {
        if reservedCount >= maxAttachments { return .tooMany }
        let size = max(0, byteCount)
        guard classify(mediaType: mediaType, byteCount: size) == .file else { return nil }
        if size > maxFileBytes { return .tooLarge }
        if max(0, stagedFileBytes) + size > maxTotalFileBytes { return .totalFileTooLarge }
        if max(0, stagedTotalBytes) + size > maxTotalAttachmentBytes { return .totalTooLarge }
        return nil
    }

    /// The size check alone, for the bytes that will be sent.
    public static func sizeRejection(byteCount: Int, kind: AttachmentKind) -> AttachmentRejection? {
        byteCount > sizeLimit(kind) ? .tooLarge : nil
    }

    /// The fail-closed check of a whole send: count, each item's own cap,
    /// file bytes, then all bytes.
    public static func capsRejection(_ items: [(kind: AttachmentKind, byteCount: Int)]) -> AttachmentRejection? {
        if items.count > maxAttachments { return .tooMany }
        var fileBytes = 0
        var totalBytes = 0
        for item in items {
            let size = max(0, item.byteCount)
            if size > sizeLimit(item.kind) { return .tooLarge }
            if item.kind == .file { fileBytes += size }
            totalBytes += size
        }
        if fileBytes > maxTotalFileBytes { return .totalFileTooLarge }
        if totalBytes > maxTotalAttachmentBytes { return .totalTooLarge }
        return nil
    }

    /// The pixel size an image is redrawn at: its long edge capped at
    /// `maxImageLongEdge`, the short edge scaled by the same ratio, both
    /// rounded to whole pixels and never below one.
    public static func fitImageDimensions(width: Double, height: Double) -> (width: Int, height: Int) {
        let safeWidth = max(1, Int(width.rounded(.toNearestOrAwayFromZero)))
        let safeHeight = max(1, Int(height.rounded(.toNearestOrAwayFromZero)))
        let longEdge = max(safeWidth, safeHeight)
        guard longEdge > maxImageLongEdge else { return (safeWidth, safeHeight) }
        let scale = Double(maxImageLongEdge) / Double(longEdge)
        return (
            max(1, Int((Double(safeWidth) * scale).rounded(.toNearestOrAwayFromZero))),
            max(1, Int((Double(safeHeight) * scale).rounded(.toNearestOrAwayFromZero)))
        )
    }
}

// MARK: Image preparation

/// What to do with a picked image before staging it. The views' module does
/// the decoding and encoding; this only decides.
public enum ImagePreparation: Hashable, Sendable {
    /// Send the original bytes. Only a PNG that already fits does this: as
    /// JPEG it would lose sharp text and transparency.
    case passThrough(mediaType: String)
    /// Redraw at this pixel size and encode as JPEG at `quality`. An image
    /// that fits is re-encoded at its own size, never enlarged.
    case reencodeJPEG(width: Int, height: Int, quality: Double, mediaType: String)

    static let pngMediaType = "image/png"
    static let jpegMediaType = "image/jpeg"

    /// The decision for an image of `width` by `height` pixels, `byteCount`
    /// bytes, of `mediaType`.
    public static func decide(width: Double, height: Double, byteCount: Int, mediaType: String) -> ImagePreparation {
        if mediaType == pngMediaType, max(width, height) <= Double(AttachmentLimits.maxImageLongEdge),
            byteCount <= AttachmentLimits.maxImageBytes
        {
            return .passThrough(mediaType: pngMediaType)
        }
        let fitted = AttachmentLimits.fitImageDimensions(width: width, height: height)
        return .reencodeJPEG(
            width: fitted.width,
            height: fitted.height,
            quality: AttachmentLimits.jpegQuality,
            mediaType: jpegMediaType
        )
    }
}
