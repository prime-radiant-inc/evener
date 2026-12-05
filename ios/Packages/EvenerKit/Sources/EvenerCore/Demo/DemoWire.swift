import AppWire
import AppWireTypes
import Foundation

// JSON-RPC framing for the demo hub's side of the socket.
//
// The envelope members (id, method, params, result, error, and an error's
// code, message and data) are AppWire's framing, not fields of any Go struct,
// so AppWireTypes has no type for them. AppWire's own client spells them the
// same way (HubConnection.swift's WireEncoding and WireCallError).

/// One frame a client sent: a request when it has an id, otherwise a
/// notification such as `initialized`.
struct DemoIncomingFrame: Decodable {
    let id: JSONValue?
    let method: String?
    let params: JSONValue?
}

struct DemoResultFrame<Result: Encodable>: Encodable {
    let id: JSONValue
    let result: Result
}

struct DemoErrorFrame: Encodable {
    let id: JSONValue
    let error: DemoWireError
}

struct DemoNotificationFrame<Params: Encodable>: Encodable {
    let method: String
    let params: Params
}

/// An error answer, shaped as `appwire.WireError` (appwire/errors.go): a code,
/// a message written for people, and `ErrorData`, whose `evenerErrorInfo` is
/// always written.
struct DemoWireError: Error, Encodable {
    let code: Int
    let message: String
    let data: ErrorData

    static let invalidRequestCode = JSONRPCErrorCode.invalidRequest
    static let methodNotFoundCode = JSONRPCErrorCode.methodNotFound
    static let invalidParamsCode = JSONRPCErrorCode.invalidParams
    static let conflictCode = JSONRPCErrorCode.conflict
    static let unavailableCode = JSONRPCErrorCode.unavailable

    /// appwire.MethodNotFound (appwire/errors.go:812-817), returned by the
    /// router for any method it has no handler for (internal/appserver/router.go:56-60).
    static func methodNotFound(_ method: String) -> Self {
        Self(code: methodNotFoundCode, message: "method not found: \(method)",
             data: ErrorData(evenerErrorInfo: .methodNotFound))
    }

    /// The connection's answer to anything but ping before initialize
    /// (internal/appserver/connection.go:289-290, appwire/errors.go:804-810).
    static let initializeRequired = Self(
        code: invalidRequestCode, message: "initialize required", data: ErrorData(evenerErrorInfo: .invalidParams))

    /// appwire.InvalidParams (appwire/errors.go:655-661).
    static func invalidParams(_ message: String) -> Self {
        Self(code: invalidParamsCode, message: message, data: ErrorData(evenerErrorInfo: .invalidParams))
    }

    /// appwire.InternalError (appwire/errors.go:820-826).
    static func internalError(_ message: String) -> Self {
        Self(code: JSONRPCErrorCode.internalError, message: message, data: ErrorData(evenerErrorInfo: .internal))
    }

    /// appwire.ResourceNotFound (appwire/errors.go:796-802).
    static func resourceNotFound(_ message: String) -> Self {
        Self(code: invalidParamsCode, message: message, data: ErrorData(evenerErrorInfo: .resourceNotFound))
    }

    /// appwire.SessionUnavailable (appwire/errors.go:1276-1282), which the
    /// local source returns for a thread it does not know
    /// (cmd/evener-hub/internal/appsource/local_daemon.go:2021).
    static func threadNotFound(_ threadID: String) -> Self {
        Self(code: unavailableCode, message: "thread not found: \(threadID)",
             data: ErrorData(evenerErrorInfo: .sessionUnavailable))
    }

    /// The navigation read's answer for a resource key that never existed
    /// (cmd/evener-hub/app_navigation.go:281-289, appwire/errors.go:1268-1274).
    static let navigationUnavailable = Self(
        code: unavailableCode, message: "navigation unavailable", data: ErrorData(evenerErrorInfo: .actionUnavailable))

    /// Every navigation param refusal (cmd/evener-hub/app_navigation.go:15-39).
    static let invalidNavigationParams = invalidParams("invalid navigation params")

    /// A retry-safe mutation refused before it was accepted: Conflict with the
    /// mutation stamps (appwire/errors.go:1022-1050). A journaled rejection
    /// also carries `cause` (agent/session_client_mutation_queue.go:581-606).
    static func mutationRefused(_ message: String, clientMutationId: String, journaled: Bool) -> Self {
        Self(code: conflictCode, message: message,
             data: ErrorData(evenerErrorInfo: .conflict, clientMutationId: clientMutationId,
                             mutationOutcome: .notAccepted, retryDisposition: .noneValue,
                             cause: journaled ? journaledRejectionCause : ""))
    }

    /// A start key already used for another payload: appwire.ConflictingMutationID
    /// marked not accepted under that key (appwire/errors.go:358-364, 1059-1062,
    /// 1146-1151).
    static func conflictingMutationID(_ message: String, clientMutationId: String) -> Self {
        Self(code: conflictCode, message: message,
             data: ErrorData(evenerErrorInfo: .conflictingMutationId, clientMutationId: clientMutationId,
                             mutationOutcome: .notAccepted, retryDisposition: .noneValue))
    }

    /// A client mutation id reused with another payload: appwire.InvalidRequest
    /// (agent/session_client_mutation.go:25,71; appwire/errors.go:804-810).
    static let mutationIDReused = Self(
        code: invalidRequestCode, message: "client mutation ID reused with a different method or payload",
        data: ErrorData(evenerErrorInfo: .invalidParams))

    /// appwire.TranscriptItemCursorStale (appwire/errors.go:666-674).
    static let transcriptCursorStale = Self(
        code: invalidParamsCode, message: "transcript item cursor is stale; refresh the thread",
        data: ErrorData(evenerErrorInfo: .transcriptItemCursorStale, retryDisposition: .automatic))

    /// appwire.SessionActivityCursorStale (appwire/errors.go:758-767).
    static let activityCursorStale = Self(
        code: invalidParamsCode, message: "session activity cursor is stale; refresh the collection",
        data: ErrorData(evenerErrorInfo: .sessionActivityCursorStale, retryDisposition: .automatic))

    /// `cause` of a rejection the session journaled
    /// (agent/session_client_mutation_queue.go:581-606).
    static let journaledRejectionCause = ErrorCause.journaledRejection
}

enum DemoWire {
    static func encode(_ value: some Encodable) -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = .withoutEscapingSlashes
        // Every value handed here is built from generated wire types, whose
        // encoders cannot fail; a failure is a bug in this file.
        return try! encoder.encode(value)
    }

    /// A byte-stable encoding for comparing content: JSONEncoder does not keep
    /// a nested object's member order from one encode to the next.
    static func fingerprint(_ value: some Encodable) -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return try! encoder.encode(value)
    }

    static func text(_ value: some Encodable) -> String {
        String(decoding: encode(value), as: UTF8.self)
    }

    /// Decodes request params the way the hub does: absent or null params
    /// read as an empty object.
    static func decode<P: Decodable>(_ type: P.Type, from params: JSONValue?) throws -> P {
        let source = params.flatMap { $0.isNull ? nil : $0 } ?? .object([:])
        do {
            return try source.decode(P.self)
        } catch {
            throw DemoWireError.invalidParams("invalid params: \(error)")
        }
    }

    static func notification<P: Encodable>(_ notification: WireNotification<P>, _ params: P) -> String {
        text(DemoNotificationFrame(method: notification.name, params: params))
    }
}
