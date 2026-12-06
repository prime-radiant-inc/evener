import EvenerCore
import Foundation
import ImageIO
import Testing
import UniformTypeIdentifiers
@testable import EvenerUI

struct SharedPhotoTests {
    @Test(arguments: ["heic", "heif"])
    func preparesFilesSharesAsInlinePhotosWhenTheyDecode(_ ext: String) async throws {
        let type = try #require(UTType(filenameExtension: ext))
        let mime = try #require(type.preferredMIMEType)
        #expect(UTType("public." + ext)?.preferredMIMEType == mime)
        var photo = try Data(contentsOf: #require(Bundle.module.url(forResource: "swatch", withExtension: "heic")))
        if ext == "heif" {
            // A HEIF free-space box extends to EOF. A source over the file cap
            // must still be offered to the image decoder before draft admission.
            photo.append(contentsOf: [0, 0, 0, 0, 0x66, 0x72, 0x65, 0x65])
            photo.append(Data(count: AttachmentLimits.maxFileBytes + 1 - photo.count))
        }
        let unreadable = Data([0, 1, 2, 3])
        let opaque = Data([4, 5])
        let files = [("photo." + ext, mime, photo), ("damaged." + ext, mime, unreadable),
                     ("archive.bin", "application/octet-stream", opaque)]
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let id = UUID()
        let folder = directory.appending(path: id.uuidString)
        let prefix = "share-files/" + id.uuidString + "/"
        try FileManager.default.createDirectory(at: folder.appending(path: prefix), withIntermediateDirectories: true)
        let records: [[String: Any]] = try files.map { name, mediaType, bytes in
            try bytes.write(to: folder.appending(path: prefix + name))
            return ["name": name, "mediaType": mediaType, "relPath": prefix + name, "size": bytes.count]
        }
        let manifest: [String: Any] = ["id": id.uuidString, "text": "", "createdAt": "2026-01-01T00:00:00Z", "files": records]
        try JSONSerialization.data(withJSONObject: manifest).write(to: folder.appending(path: "share-" + id.uuidString + ".json"))
        let inbox = ShareInbox(directory: directory)
        let share = try #require(inbox.pending().first)
        let prepared = try await SharedItems.attachments(for: share, in: inbox)

        try #require(prepared.count == 3)
        #expect(prepared[0].kind == .image)
        #expect(prepared[0].name == "photo.jpg")
        #expect(prepared[0].mediaType == UTType.jpeg.preferredMIMEType)
        let source = try #require(CGImageSourceCreateWithData(prepared[0].data as CFData, nil))
        #expect(CGImageSourceGetType(source) as String? == UTType.jpeg.identifier)
        #expect(CGImageSourceCreateImageAtIndex(source, 0, nil)?.width == 16)
        #expect(prepared[1].kind == .file && prepared[1].data == unreadable && prepared[1].mediaType == mime)
        #expect(prepared[2].kind == .file && prepared[2].data == opaque)
        #expect(AttachmentLimits.capsRejection(prepared.map { ($0.kind, $0.data.count) }) == nil)
    }
}
