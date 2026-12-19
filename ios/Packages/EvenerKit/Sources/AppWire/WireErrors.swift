import AppWireTypes
import Foundation

/// The hub answered a call with an error envelope: `{code, message, data}`.
///
/// Branch on `evenerErrorInfo`, never on `code` (unrelated errors share a
/// code) or `message` (it is written for people). `data` is read as the
/// generated `ErrorData` every hub error carries; its mutation fields decide
/// whether a retry is safe. Anything else the hub attached stays in `data`,
/// for the refusal's own error data type to decode.
public struct WireCallError: Error, Equatable, Sendable {
    public let code: Int
    public let message: String
    public let data: JSONValue?
    /// `data` as the standard error data, or nil when `data` is absent or is
    /// not an object of that shape.
    public let errorData: ErrorData?

    // Go leaves the mutation members out when empty and writes an empty
    // `evenerErrorInfo` on an error without a discriminator, so each property
    // is nil when its member is absent or empty.
    public var evenerErrorInfo: String? { errorData.flatMap { nonEmpty($0.evenerErrorInfo.rawValue) } }
    public var clientMutationId: String? { errorData.flatMap { nonEmpty($0.clientMutationId) } }
    public var mutationOutcome: MutationOutcome? {
        errorData.flatMap { $0.mutationOutcome.rawValue.isEmpty ? nil : $0.mutationOutcome }
    }
    public var retryDisposition: RetryDisposition? {
        errorData.flatMap { $0.retryDisposition.rawValue.isEmpty ? nil : $0.retryDisposition }
    }
    /// Why a harness failed to launch, as a refused or uncertain start or
    /// resume reports it; nil when the hub sent no diagnostic.
    public var harnessDiagnostic: HarnessDiagnostic? { harnessLaunchData?.diagnostic }
    /// `harnessDiagnostic` as the hub rendered it for reading and copying;
    /// nil when the hub sent no text.
    public var harnessDiagnosticText: String? { harnessLaunchData.flatMap { nonEmpty($0.diagnosticText) } }

    private var harnessLaunchData: HarnessMissingErrorData? { try? data?.decode(HarnessMissingErrorData.self) }

    public init(code: Int, message: String, data: JSONValue?) {
        self.code = code
        self.message = message
        self.data = data
        if case .object? = data {
            errorData = try? data?.decode(ErrorData.self)
        } else {
            errorData = nil
        }
    }

    static let invalidRequestCode = JSONRPCErrorCode.invalidRequest
}

private func nonEmpty(_ value: String) -> String? {
    value.isEmpty ? nil : value
}

extension WireCallError: Decodable {
    /// Decodes the error object as the generated `WireError`; a null or
    /// absent `data` is no data.
    public init(from decoder: any Decoder) throws {
        let envelope = try WireError(from: decoder)
        self.init(code: envelope.code, message: envelope.message, data: envelope.data == .null ? nil : envelope.data)
    }
}

/// A call that ended without an answer from the hub, or a connection that
/// cannot be used.
public enum HubConnectionError: Error, Equatable, Sendable {
    /// The request went out and the socket dropped before its answer came
    /// back. Whether the hub acted on it is unknown; it was not resent.
    case connectionLost
    /// The request went out and no answer came back in time. Whether the hub
    /// acted on it is unknown.
    case timedOut
    /// No connection became ready before the call's deadline, so the request
    /// was never sent.
    case notConnected
    /// The hub refused the credentials (HTTP 401 on the upgrade).
    case unauthorized
    /// The hub refused this app's protocol as too old. The app must update.
    case upgradeRequired
    /// The hub refused or answered the handshake in a way this app cannot
    /// speak to; the hub must change.
    case hubIncompatible
    /// The connection was closed for good.
    case closed
}
