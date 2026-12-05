import Foundation

/// A plain HTTP request to a hub's unauthenticated routes.
public struct HubHTTPRequest: Sendable, Equatable {
    public enum Method: String, Sendable {
        case get = "GET"
        case post = "POST"
    }

    public var method: Method
    public var url: URL
    public var headers: [String: String]
    public var body: Data?

    public init(method: Method, url: URL, headers: [String: String] = [:], body: Data? = nil) {
        self.method = method
        self.url = url
        self.headers = headers
        self.body = body
    }
}

public struct HubHTTPResponse: Sendable, Equatable {
    public var status: Int
    /// The body of a 2xx reply. Empty for any other status: those bodies are
    /// never read.
    public var body: Data
    public var mediaType: String?
    public var truncated: Bool
    /// The hub's size of the whole document when it served a capped preview.
    public var documentSize: Int64?

    public init(status: Int, body: Data, mediaType: String? = nil, truncated: Bool = false, documentSize: Int64? = nil) {
        self.status = status
        self.body = body
        self.mediaType = mediaType
        self.truncated = truncated
        self.documentSize = documentSize
    }
}

public enum HubHTTPError: Error, Equatable, Sendable {
    /// No reply: the address did not answer, the connection failed, the
    /// request ran out of time, or it was cancelled.
    case unreachable
    /// The reply grew past the caller's limit and was abandoned unread.
    case responseTooLarge
}

/// The HTTP boundary pairing and the reachability probe go through, so tests
/// can script replies without a network.
///
/// A conforming client sends no Origin header, no cookies and no credentials
/// beyond the request's own headers, follows no redirects, bounds the whole
/// exchange in time, reads a body only for a 2xx status, and stops reading
/// (cancelling the request) once the body passes `responseLimit` bytes.
public protocol HubHTTPClient: Sendable {
    func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse
    func download(_ request: HubHTTPRequest, to destination: URL) async throws -> Int
}

extension HubHTTPClient {
    public func download(_ request: HubHTTPRequest, to destination: URL) async throws -> Int {
        let response = try await send(request, responseLimit: Int.max)
        if (200..<300).contains(response.status) { try response.body.write(to: destination, options: .atomic) }
        return response.status
    }
}

/// HubHTTPClient over URLSession.
public final class URLSessionHubHTTPClient: HubHTTPClient {
    private let session: URLSession
    private let fileTransfers: URLSession

    public convenience init() {
        self.init(configuration: Self.configuration())
    }

    init(configuration: URLSessionConfiguration) {
        session = URLSession(configuration: configuration, delegate: RedirectRefusal(), delegateQueue: nil)
        // A whole-file transfer can outlast a pairing probe's deadline.
        let transfers = configuration.copy() as! URLSessionConfiguration
        transfers.timeoutIntervalForRequest = 60
        transfers.timeoutIntervalForResource = 3600
        fileTransfers = URLSession(configuration: transfers, delegate: RedirectRefusal(), delegateQueue: nil)
    }

    deinit {
        session.finishTasksAndInvalidate()
        fileTransfers.finishTasksAndInvalidate()
    }

    /// Ephemeral, with no cookie store, cache or credential store. The
    /// resource timeout bounds the whole exchange, as the reference client's
    /// ten-second deadline does (mobile-native PairingApproval).
    static func configuration() -> URLSessionConfiguration {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.httpCookieStorage = nil
        configuration.httpShouldSetCookies = false
        configuration.httpCookieAcceptPolicy = .never
        configuration.urlCache = nil
        configuration.urlCredentialStorage = nil
        configuration.requestCachePolicy = .reloadIgnoringLocalAndRemoteCacheData
        configuration.timeoutIntervalForRequest = 10
        configuration.timeoutIntervalForResource = 10
        return configuration
    }

    public func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        var urlRequest = URLRequest(url: request.url)
        urlRequest.httpMethod = request.method.rawValue
        urlRequest.httpBody = request.body
        urlRequest.httpShouldHandleCookies = false
        for (name, value) in request.headers {
            urlRequest.setValue(value, forHTTPHeaderField: name)
        }

        let bytes: URLSession.AsyncBytes
        let response: URLResponse
        do {
            (bytes, response) = try await session.bytes(for: urlRequest)
        } catch {
            throw .unreachable
        }
        guard let http = response as? HTTPURLResponse else {
            bytes.task.cancel()
            throw .unreachable
        }
        guard (200..<300).contains(http.statusCode) else {
            bytes.task.cancel()
            return HubHTTPResponse(status: http.statusCode, body: Data())
        }
        if http.expectedContentLength > Int64(responseLimit) {
            bytes.task.cancel()
            throw .responseTooLarge
        }
        var body = Data()
        do {
            for try await byte in bytes {
                if body.count == responseLimit {
                    bytes.task.cancel()
                    throw HubHTTPError.responseTooLarge
                }
                body.append(byte)
            }
        } catch let error as HubHTTPError {
            throw error
        } catch {
            throw .unreachable
        }
        return HubHTTPResponse(status: http.statusCode, body: body, mediaType: http.mimeType,
                               truncated: http.value(forHTTPHeaderField: "X-Doc-Truncated") == "true",
                               documentSize: http.value(forHTTPHeaderField: "X-Doc-Total-Size").flatMap(Int64.init))
    }

    /// Whole files go directly to disk. A refused response leaves the destination untouched.
    public func download(_ request: HubHTTPRequest, to destination: URL) async throws -> Int {
        var urlRequest = URLRequest(url: request.url)
        urlRequest.allHTTPHeaderFields = request.headers
        urlRequest.httpShouldHandleCookies = false
        let (file, response) = try await fileTransfers.download(for: urlRequest)
        guard let response = response as? HTTPURLResponse else { throw HubHTTPError.unreachable }
        if (200..<300).contains(response.statusCode) {
            try FileManager.default.moveItem(at: file, to: destination)
        }
        return response.statusCode
    }
}

/// Answers every redirect with "do not follow", so the redirect itself is the
/// reply. A hub's pairing and health routes never redirect.
private final class RedirectRefusal: NSObject, URLSessionTaskDelegate, Sendable {
    func urlSession(
        _ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
        newRequest request: URLRequest
    ) async -> URLRequest? {
        nil
    }
}
