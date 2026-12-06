import AppWireTypes
import Foundation
import HubPairing

// Ported from appwire-client/typescript/transcriptItems.ts (image mapping)
// and mobile-native/src/transcriptImageSource.ts (fetching).

extension ItemImage {
    /// The images a person sent or steered with, in order. Each `src` is the
    /// first of: the hub's url; the inline bytes as a data URI; the
    /// sha-addressed route `/s/<route>/images/<sha>` when the session route
    /// is known and `metadata["sha"]` is 64 lowercase hex digits; the path;
    /// the name; else "". Bytes come before the route because they always
    /// render, while the route 404s for a session missing from the hub's index.
    ///
    /// An empty list is nil: input images are never removed, so an empty list
    /// says nothing about them.
    static func inputImages(_ images: [InputItem], imageSessionRoute: String?) -> [ItemImage]? {
        guard !images.isEmpty else { return nil }
        return images.map { image in
            let src =
                image.url.nonEmpty ?? inlineSource(image) ?? shaRouteSource(image, imageSessionRoute)
                ?? image.path.nonEmpty ?? image.name.nonEmpty ?? ""
            return ItemImage(src: src, name: image.name.nonEmpty, path: image.path.nonEmpty)
        }
    }

    /// A tool's output images. Each `src` is the url, else the path, else the
    /// name, else the source. Nil when the wire sent none; an empty list is
    /// the hub saying the item's output images are gone.
    static func outputImages(_ images: [OutputImage]?) -> [ItemImage]? {
        images.map { images in
            images.map { image in
                ItemImage(
                    src: image.url.nonEmpty ?? image.path.nonEmpty ?? image.name.nonEmpty ?? image.source,
                    name: image.name.nonEmpty,
                    path: image.path.nonEmpty,
                    source: image.source.nonEmpty
                )
            }
        }
    }

    /// The escaped route segment the hub serves a session's sha-addressed
    /// image bytes under, or nil when `sessionId` names none: empty, or
    /// holding a slash. Pass the thread's session id (falling back to its
    /// thread id), never its ref, which can name a different session.
    public static func sessionRoute(forSessionId sessionId: String) -> String? {
        if sessionId.isEmpty || sessionId.contains("/") { return nil }
        return URLComponentEscaping.escape(sessionId)
    }

    private static func inlineSource(_ image: InputItem) -> String? {
        guard !image.data.isEmpty, !image.mediaType.isEmpty else { return nil }
        return "data:\(image.mediaType);base64,\(image.data.base64EncodedString())"
    }

    private static func shaRouteSource(_ image: InputItem, _ route: String?) -> String? {
        guard let route, !route.isEmpty, let sha = image.metadata["sha"], isImageSHA(sha) else { return nil }
        return "/s/\(route)/images/\(sha)"
    }

    /// `^[0-9a-f]{64}$`.
    private static func isImageSHA(_ value: String) -> Bool {
        value.unicodeScalars.count == 64
            && value.unicodeScalars.allSatisfy { ("0"..."9").contains($0) || ("a"..."f").contains($0) }
    }
}

/// Where a transcript image's bytes come from, decided from its `src`.
public enum TranscriptImageSource: Hashable, Sendable {
    /// The bytes were in the item itself (a base64 `data:image/...` URI).
    case inline(Data)
    /// Fetch this URL with `HubSession.get`, which sends the hub's token only
    /// when the URL is on the hub.
    case remote(URL)
    /// Nothing fetchable: empty, unparseable, not http or https, carrying
    /// user info, or a data URI that is not a base64 image.
    case unavailable

    /// Resolves `src` against the hub's origin, as a browser resolves an
    /// image's src against the page.
    public init(src: String, hubOrigin: HubOrigin) {
        if let bytes = Self.base64ImageData(src) {
            self = .inline(bytes)
            return
        }
        guard !src.isEmpty, let url = URL(string: src, relativeTo: hubOrigin.root)?.absoluteURL,
            let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https",
            url.host() != nil, url.user == nil, url.password == nil
        else {
            self = .unavailable
            return
        }
        self = .remote(url)
    }

    /// The bytes of a `data:image/<subtype>;base64,<data>` URI, matched with
    /// ASCII case folding as the reference's /i pattern is, or nil when `src`
    /// is not one or its data is not base64.
    private static func base64ImageData(_ src: String) -> Data? {
        var rest = Substring(src).unicodeScalars[...]
        func consume(_ literal: String) -> Bool {
            for expected in literal.unicodeScalars {
                guard let scalar = rest.first, scalar.isASCII,
                    Character(scalar).lowercased() == String(expected)
                else { return false }
                rest.removeFirst()
            }
            return true
        }
        guard consume("data:image/") else { return nil }
        let subtype = rest.prefix { $0.isASCII && (Character($0).isLetter || Character($0).isNumber || ".+-".unicodeScalars.contains($0)) }
        guard !subtype.isEmpty else { return nil }
        rest.removeFirst(subtype.count)
        guard consume(";base64,") else { return nil }
        return Data(base64Encoded: String(String.UnicodeScalarView(rest)))
    }
}
