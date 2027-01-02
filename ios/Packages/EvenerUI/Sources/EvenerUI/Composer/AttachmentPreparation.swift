import CoreGraphics
import EvenerCore
import Foundation
import ImageIO
import PhotosUI
import SwiftUI
import UIKit
import UniformTypeIdentifiers

/// Something the person picked, read and made ready to stage in the
/// composer.
struct PreparedAttachment: Sendable {
    var kind: AttachmentKind
    var mediaType: String
    var data: Data
    var name: String?
}

/// Why a pick could not be made ready.
enum AttachmentPreparationError: Error {
    /// Its bytes could not be read, or are not what they claim to be.
    case unreadable
    /// A file too large to stage, known from its size before it was read.
    case tooLarge
}

/// Where a pick came from. Each source is read and prepared off the main
/// actor: reading a photo from the library, decoding it, drawing it smaller
/// and encoding it all take long enough to drop frames.
enum AttachmentSource: Sendable {
    case photo(PhotosPickerItem)
    /// A photo the camera just took, or an image from the pasteboard.
    case image(UIImage, name: String?)
    case file(URL)

    /// What this pick is once staged, for the words of a refusal.
    var kindIfRefused: AttachmentKind {
        switch self {
        case .photo, .image: .image
        case .file: .file
        }
    }

    @concurrent
    func prepared() async throws -> ComposerAttachment {
        let prepared: PreparedAttachment
        switch self {
        case .photo(let item):
            guard let data = try await item.loadTransferable(type: Data.self) else {
                throw AttachmentPreparationError.unreadable
            }
            prepared = try ImagePreparer.photo(data: data, name: nil)
        case .image(let image, let name):
            // PNG keeps a screenshot's text sharp; the preparer turns
            // anything too large into a JPEG.
            guard let data = image.pngData() else { throw AttachmentPreparationError.unreadable }
            prepared = try ImagePreparer.photo(data: data, name: name)
        case .file(let url):
            prepared = try Self.file(at: url)
        }
        return ComposerAttachment(marker: 0, kind: prepared.kind, mediaType: prepared.mediaType,
                                  data: prepared.data, name: prepared.name)
    }

    private static func file(at url: URL) throws -> PreparedAttachment {
        // A file from the document picker is readable only between these
        // two calls.
        let scoped = url.startAccessingSecurityScopedResource()
        defer { if scoped { url.stopAccessingSecurityScopedResource() } }
        let values = try? url.resourceValues(forKeys: [.fileSizeKey, .contentTypeKey])
        // Nothing larger than the largest thing a draft can hold is read
        // into memory.
        if let size = values?.fileSize, size > AttachmentLimits.maxImageSourceBytes {
            throw AttachmentPreparationError.tooLarge
        }
        guard let data = try? Data(contentsOf: url) else { throw AttachmentPreparationError.unreadable }
        let type = values?.contentType ?? UTType(filenameExtension: url.pathExtension)
        let mediaType = type?.preferredMIMEType ?? "application/octet-stream"
        let name = url.lastPathComponent
        if AttachmentLimits.classify(mediaType: mediaType, byteCount: data.count) == .image,
            let image = try? ImagePreparer.image(data: data, mediaType: mediaType, name: name)
        {
            return image
        }
        // Everything else, and an image that will not decode, goes as the
        // file it is.
        return PreparedAttachment(kind: .file, mediaType: mediaType, data: data, name: name)
    }
}

/// Makes an image ready to send, following the decision `ImagePreparation`
/// makes: a PNG that already fits goes as it is, and anything else is drawn
/// at the size it gives and encoded as a JPEG. Synchronous and free of
/// shared state, so it runs wherever it is called from; `AttachmentSource`
/// calls it off the main actor.
enum ImagePreparer {
    /// A photo from the library, the camera or the pasteboard. Whatever its
    /// format, it becomes an image the hub takes inline.
    static func photo(data: Data, name: String?) throws -> PreparedAttachment {
        guard let source = CGImageSourceCreateWithData(data as CFData, nil),
            let type = CGImageSourceGetType(source).flatMap({ UTType($0 as String) })
        else { throw AttachmentPreparationError.unreadable }
        return try image(source: source, data: data, mediaType: type.preferredMIMEType ?? "", name: name)
    }

    /// A picked file that is a raster image the hub takes inline.
    static func image(data: Data, mediaType: String, name: String?) throws -> PreparedAttachment {
        guard let source = CGImageSourceCreateWithData(data as CFData, nil) else {
            throw AttachmentPreparationError.unreadable
        }
        return try image(source: source, data: data, mediaType: mediaType, name: name)
    }

    private static func image(source: CGImageSource, data: Data, mediaType: String, name: String?) throws
        -> PreparedAttachment
    {
        guard let properties = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString: Any],
            let width = (properties[kCGImagePropertyPixelWidth] as? NSNumber)?.doubleValue,
            let height = (properties[kCGImagePropertyPixelHeight] as? NSNumber)?.doubleValue,
            width >= 1, height >= 1, width * height <= Double(AttachmentLimits.maxSourcePixels)
        else { throw AttachmentPreparationError.unreadable }

        switch ImagePreparation.decide(width: width, height: height, byteCount: data.count, mediaType: mediaType) {
        case .passThrough(let mediaType):
            return PreparedAttachment(kind: .image, mediaType: mediaType, data: data, name: name)
        case .reencodeJPEG(let width, let height, let quality, let mediaType):
            let encoded = try jpeg(source: source, longEdge: max(width, height), quality: quality)
            return PreparedAttachment(kind: .image, mediaType: mediaType, data: encoded, name: name.map(jpegName))
        }
    }

    /// The image drawn with its long edge at `longEdge` pixels, upright, on
    /// white, as JPEG bytes. ImageIO decodes straight to the smaller size, so
    /// a large photo is never held at full size.
    private static func jpeg(source: CGImageSource, longEdge: Int, quality: Double) throws -> Data {
        let options: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceThumbnailMaxPixelSize: longEdge,
            kCGImageSourceShouldCacheImmediately: true,
        ]
        guard let scaled = CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary) else {
            throw AttachmentPreparationError.unreadable
        }
        // JPEG has no transparency: what was clear becomes paper white, not
        // the black an encoder leaves.
        let opaque = flattened(scaled) ?? scaled
        let output = NSMutableData()
        guard
            let destination = CGImageDestinationCreateWithData(
                output, UTType.jpeg.identifier as CFString, 1, nil)
        else { throw AttachmentPreparationError.unreadable }
        CGImageDestinationAddImage(
            destination, opaque, [kCGImageDestinationLossyCompressionQuality: quality] as CFDictionary)
        guard CGImageDestinationFinalize(destination) else { throw AttachmentPreparationError.unreadable }
        return output as Data
    }

    private static func flattened(_ image: CGImage) -> CGImage? {
        switch image.alphaInfo {
        case .none, .noneSkipFirst, .noneSkipLast:
            return image
        default:
            break
        }
        guard
            let context = CGContext(
                data: nil, width: image.width, height: image.height, bitsPerComponent: 8, bytesPerRow: 0,
                space: CGColorSpace(name: CGColorSpace.sRGB) ?? CGColorSpaceCreateDeviceRGB(),
                bitmapInfo: CGImageAlphaInfo.noneSkipLast.rawValue)
        else { return nil }
        let bounds = CGRect(x: 0, y: 0, width: image.width, height: image.height)
        context.setFillColor(gray: 1, alpha: 1)
        context.fill(bounds)
        context.draw(image, in: bounds)
        return context.makeImage()
    }

    /// A small image for a chip, upright, with its long edge at `side`
    /// pixels.
    static func thumbnail(data: Data, side: Int) -> UIImage? {
        guard let source = CGImageSourceCreateWithData(data as CFData, nil) else { return nil }
        let options: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceThumbnailMaxPixelSize: side,
            kCGImageSourceShouldCacheImmediately: true,
        ]
        return CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary).map { UIImage(cgImage: $0) }
    }

    private static func jpegName(_ name: String) -> String {
        let stem = (name as NSString).deletingPathExtension
        return (stem.isEmpty ? name : stem) + ".jpg"
    }
}
