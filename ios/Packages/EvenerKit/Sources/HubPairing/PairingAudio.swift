import Foundation
import zlib

extension PairingInvitation {
    /// PCM at 44.1 kHz for receivers using Evener's acoustic setup protocol.
    public var audioSamples: [Float] {
        let frames = audioFrames
        let silence = [Float](repeating: 0, count: 4410)
        let tones = [1500, 2100, 2700, 3300].map { frequency in
            (0..<441).map { index in
                let fade = min(1, Double(min(index, 440 - index)) / 8)
                return Float(0.65 * fade * sin(2 * .pi * Double(frequency * index) / 44100))
            }
        }
        var samples = silence
        samples.reserveCapacity(8820 + frames.count * 406 * 441)
        for frame in frames {
            var symbols = Array(repeating: 0, count: 16) + Array(repeating: 3, count: 16) + [0, 1, 3, 2, 1, 0, 2, 3]
            for byte in frame {
                var word = 0
                var parity = 0
                for (bit, position) in [3, 5, 6, 7, 9, 10, 11, 12].enumerated() where byte & (1 << bit) != 0 {
                    word |= 1 << (position - 1)
                    parity ^= position
                }
                for position in [1, 2, 4, 8] where parity & position != 0 { word |= 1 << (position - 1) }
                symbols += (0..<6).map { (word >> ($0 * 2)) & 3 }
            }
            for symbol in symbols { samples += tones[symbol] }
            samples += repeatElement(0, count: 12 * 441)
        }
        samples += silence
        return samples
    }

    var audioFrames: [[UInt8]] {
        let message = [UInt8](bytes)
        func checksum(_ bytes: [UInt8]) -> [UInt8] {
            let crc = UInt32(crc32(0, bytes, UInt32(bytes.count)))
            return (0..<4).map { UInt8(truncatingIfNeeded: crc >> (8 * $0)) }
        }
        let identifier = checksum(message)
        return stride(from: 0, to: message.count, by: 48).map { start in
            var frame = [UInt8(start / 48), UInt8(truncatingIfNeeded: message.count), UInt8(message.count >> 8)] + identifier
            frame += message[start..<min(start + 48, message.count)]
            frame += repeatElement(0, count: 55 - frame.count)
            return frame + checksum(frame)
        }
    }
}
