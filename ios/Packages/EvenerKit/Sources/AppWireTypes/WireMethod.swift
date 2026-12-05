/// A hub method together with the types it takes and returns, so a call site
/// cannot pair a method name with the wrong params or result.
///
/// The generated catalog declares one static member per method:
/// `connection.call(.threadRead, params)`.
public struct WireMethod<Params: Encodable & Sendable, Result: Decodable & Sendable>: Hashable, Sendable {
    public let name: String

    public init(_ name: String) {
        self.name = name
    }
}

/// A hub notification together with the type of its params.
public struct WireNotification<Params: Decodable & Sendable>: Hashable, Sendable {
    public let name: String

    public init(_ name: String) {
        self.name = name
    }
}

/// Params for a method that takes none. Encodes as an empty object, and
/// decodes from any object or null, as Go's EmptyParams does.
public struct NoParams: Codable, Hashable, Sendable {
    public init() {}

    public init(from decoder: any Decoder) throws {
        if try decoder.singleValueContainer().decodeNil() {
            return
        }
        _ = try decoder.container(keyedBy: WireCodingKey.self)
    }

    public func encode(to encoder: any Encoder) throws {
        _ = encoder.container(keyedBy: WireCodingKey.self)
    }
}
