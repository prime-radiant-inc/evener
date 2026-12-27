import Foundation
import FoundationNetworking
import Glibc

public typealias OSStatus = Int32

func memset_s(_ at: UnsafeMutableRawPointer?, _ size: Int, _ byte: Int32, _ count: Int) -> Int32 {
    if let at { memset(at, byte, count) }
    return 0
}

// URLSessionHubHTTPClient reads a reply byte by byte, which corelibs
// Foundation has no call for. The simulator hands the app its own HTTP
// client; this only has to compile and fetch.
extension URLSession {
    struct AsyncBytes: AsyncSequence {
        typealias Element = UInt8
        let task = Task_()
        let data: Data

        struct Task_ { func cancel() {} }

        struct AsyncIterator: AsyncIteratorProtocol {
            var bytes: Data.Iterator
            mutating func next() async throws -> UInt8? { bytes.next() }
        }

        func makeAsyncIterator() -> AsyncIterator { AsyncIterator(bytes: data.makeIterator()) }
    }

    func bytes(for request: URLRequest) async throws -> (AsyncBytes, URLResponse) {
        let (data, response) = try await data(for: request)
        return (AsyncBytes(data: data), response)
    }
}
