import Foundation

// The two digests the app takes from CryptoKit: SHA-256 and SHA-512
// (FIPS 180-4), with CryptoKit's names.

public struct SHA256Digest: Sequence, Sendable, Hashable {
    let bytes: [UInt8]
    public func makeIterator() -> Array<UInt8>.Iterator { bytes.makeIterator() }
}

public struct SHA512Digest: Sequence, Sendable, Hashable {
    let bytes: [UInt8]
    public func makeIterator() -> Array<UInt8>.Iterator { bytes.makeIterator() }
}

public enum SHA256 {
    public static func hash(data: some Collection<UInt8>) -> SHA256Digest {
        var state = initial
        var w = [UInt32](repeating: 0, count: 64)
        let message = padded(data, block: 64)
        message.withUnsafeBufferPointer { bytes in
            for start in stride(from: 0, to: bytes.count, by: 64) {
                for i in 0..<16 {
                    let at = start + i * 4
                    w[i] = UInt32(bytes[at]) << 24 | UInt32(bytes[at + 1]) << 16 | UInt32(bytes[at + 2]) << 8 | UInt32(bytes[at + 3])
                }
                for i in 16..<64 {
                    let a = w[i - 15], b = w[i - 2]
                    let s0 = rotated(a, 7) ^ rotated(a, 18) ^ (a >> 3)
                    let s1 = rotated(b, 17) ^ rotated(b, 19) ^ (b >> 10)
                    w[i] = w[i - 16] &+ s0 &+ w[i - 7] &+ s1
                }
                var v = state
                for i in 0..<64 {
                    let s1 = rotated(v[4], 6) ^ rotated(v[4], 11) ^ rotated(v[4], 25)
                    let choice = (v[4] & v[5]) ^ (~v[4] & v[6])
                    let first = v[7] &+ s1 &+ choice &+ k[i] &+ w[i]
                    let s0 = rotated(v[0], 2) ^ rotated(v[0], 13) ^ rotated(v[0], 22)
                    let second = s0 &+ ((v[0] & v[1]) ^ (v[0] & v[2]) ^ (v[1] & v[2]))
                    v[7] = v[6]; v[6] = v[5]; v[5] = v[4]; v[4] = v[3] &+ first
                    v[3] = v[2]; v[2] = v[1]; v[1] = v[0]; v[0] = first &+ second
                }
                for i in 0..<8 { state[i] &+= v[i] }
            }
        }
        return SHA256Digest(bytes: state.flatMap(bigEndianBytes))
    }

    private static let initial: [UInt32] = [
        0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
    ]
    private static let k: [UInt32] = SHA512.k.prefix(64).map { UInt32($0 >> 32) }
}

public enum SHA512 {
    public static func hash(data: some Collection<UInt8>) -> SHA512Digest {
        var state = initial
        var w = [UInt64](repeating: 0, count: 80)
        let message = padded(data, block: 128)
        message.withUnsafeBufferPointer { bytes in
            for start in stride(from: 0, to: bytes.count, by: 128) {
                for i in 0..<16 {
                    w[i] = (0..<8).reduce(UInt64(0)) { $0 << 8 | UInt64(bytes[start + i * 8 + $1]) }
                }
                for i in 16..<80 {
                    let a = w[i - 15], b = w[i - 2]
                    let s0 = rotated(a, 1) ^ rotated(a, 8) ^ (a >> 7)
                    let s1 = rotated(b, 19) ^ rotated(b, 61) ^ (b >> 6)
                    w[i] = w[i - 16] &+ s0 &+ w[i - 7] &+ s1
                }
                var v = state
                for i in 0..<80 {
                    let s1 = rotated(v[4], 14) ^ rotated(v[4], 18) ^ rotated(v[4], 41)
                    let choice = (v[4] & v[5]) ^ (~v[4] & v[6])
                    let first = v[7] &+ s1 &+ choice &+ k[i] &+ w[i]
                    let s0 = rotated(v[0], 28) ^ rotated(v[0], 34) ^ rotated(v[0], 39)
                    let second = s0 &+ ((v[0] & v[1]) ^ (v[0] & v[2]) ^ (v[1] & v[2]))
                    v[7] = v[6]; v[6] = v[5]; v[5] = v[4]; v[4] = v[3] &+ first
                    v[3] = v[2]; v[2] = v[1]; v[1] = v[0]; v[0] = first &+ second
                }
                for i in 0..<8 { state[i] &+= v[i] }
            }
        }
        return SHA512Digest(bytes: state.flatMap(bigEndianBytes))
    }

    private static let initial: [UInt64] = [
        0x6a09e667f3bcc908, 0xbb67ae8584caa73b, 0x3c6ef372fe94f82b, 0xa54ff53a5f1d36f1,
        0x510e527fade682d1, 0x9b05688c2b3e6c1f, 0x1f83d9abfb41bd6b, 0x5be0cd19137e2179,
    ]
    fileprivate static let k: [UInt64] = [
        0x428a2f98d728ae22, 0x7137449123ef65cd, 0xb5c0fbcfec4d3b2f, 0xe9b5dba58189dbbc, 0x3956c25bf348b538,
        0x59f111f1b605d019, 0x923f82a4af194f9b, 0xab1c5ed5da6d8118, 0xd807aa98a3030242, 0x12835b0145706fbe,
        0x243185be4ee4b28c, 0x550c7dc3d5ffb4e2, 0x72be5d74f27b896f, 0x80deb1fe3b1696b1, 0x9bdc06a725c71235,
        0xc19bf174cf692694, 0xe49b69c19ef14ad2, 0xefbe4786384f25e3, 0x0fc19dc68b8cd5b5, 0x240ca1cc77ac9c65,
        0x2de92c6f592b0275, 0x4a7484aa6ea6e483, 0x5cb0a9dcbd41fbd4, 0x76f988da831153b5, 0x983e5152ee66dfab,
        0xa831c66d2db43210, 0xb00327c898fb213f, 0xbf597fc7beef0ee4, 0xc6e00bf33da88fc2, 0xd5a79147930aa725,
        0x06ca6351e003826f, 0x142929670a0e6e70, 0x27b70a8546d22ffc, 0x2e1b21385c26c926, 0x4d2c6dfc5ac42aed,
        0x53380d139d95b3df, 0x650a73548baf63de, 0x766a0abb3c77b2a8, 0x81c2c92e47edaee6, 0x92722c851482353b,
        0xa2bfe8a14cf10364, 0xa81a664bbc423001, 0xc24b8b70d0f89791, 0xc76c51a30654be30, 0xd192e819d6ef5218,
        0xd69906245565a910, 0xf40e35855771202a, 0x106aa07032bbd1b8, 0x19a4c116b8d2d0c8, 0x1e376c085141ab53,
        0x2748774cdf8eeb99, 0x34b0bcb5e19b48a8, 0x391c0cb3c5c95a63, 0x4ed8aa4ae3418acb, 0x5b9cca4f7763e373,
        0x682e6ff3d6b2b8a3, 0x748f82ee5defb2fc, 0x78a5636f43172f60, 0x84c87814a1f0ab72, 0x8cc702081a6439ec,
        0x90befffa23631e28, 0xa4506cebde82bde9, 0xbef9a3f7b2c67915, 0xc67178f2e372532b, 0xca273eceea26619c,
        0xd186b8c721c0c207, 0xeada7dd6cde0eb1e, 0xf57d4f7fee6ed178, 0x06f067aa72176fba, 0x0a637dc5a2c898a6,
        0x113f9804bef90dae, 0x1b710b35131c471b, 0x28db77f523047d84, 0x32caab7b40c72493, 0x3c9ebe0a15c9bebc,
        0x431d67c49c100d4c, 0x4cc5d4becb3e42b6, 0x597f299cfc657e2a, 0x5fcb6fab3ad6faec, 0x6c44198c4a475817,
    ]
}

private func rotated<T: FixedWidthInteger>(_ value: T, _ count: T) -> T {
    value >> count | value << (T(T.bitWidth) - count)
}

private func bigEndianBytes<T: FixedWidthInteger>(_ value: T) -> [UInt8] {
    withUnsafeBytes(of: value.bigEndian, Array.init)
}

private func padded(_ data: some Collection<UInt8>, block: Int) -> [UInt8] {
    var message = Array(data)
    let bits = UInt64(message.count) * 8
    message.append(0x80)
    // The length field is an eighth of a block; its upper half stays zero in SHA-512.
    let length = block / 8
    let zeros = (block - (message.count + length) % block) % block + length - 8
    message.append(contentsOf: repeatElement(0, count: zeros))
    message.append(contentsOf: bigEndianBytes(bits))
    return message
}

/// X25519 keys for pairing, on the TweetNaCl the app already carries.
public enum Curve25519 {
    public enum KeyAgreement {
        public struct PublicKey: Sendable {
            public let rawRepresentation: Data
        }

        public struct PrivateKey: Sendable {
            public let rawRepresentation: Data

            public init() {
                var random = SystemRandomNumberGenerator()
                rawRepresentation = Data((0..<32).map { _ in UInt8.random(in: .min ... .max, using: &random) })
            }

            public init(rawRepresentation: some Collection<UInt8>) throws {
                guard rawRepresentation.count == 32 else { throw CocoaError(.coderInvalidValue) }
                self.rawRepresentation = Data(rawRepresentation)
            }

            public var publicKey: PublicKey {
                var point = [UInt8](repeating: 0, count: 32)
                _ = crypto_scalarmult_base(&point, Array(rawRepresentation))
                return PublicKey(rawRepresentation: Data(point))
            }
        }
    }
}

@_silgen_name("crypto_scalarmult_curve25519_tweet_base")
private func crypto_scalarmult_base(_ point: UnsafeMutablePointer<UInt8>, _ scalar: UnsafePointer<UInt8>) -> Int32
