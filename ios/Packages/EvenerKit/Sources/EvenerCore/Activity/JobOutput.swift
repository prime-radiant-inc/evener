import AppWire
import AppWireTypes
import Foundation
import Observation

// Decoding ported from appwire-client/typescript/jobOutput.ts; polling from
// mobile-native/src/subagents/useShellJobOutput.ts; older paging and the
// pruned rebase from cmd/evener-hub/frontend/src/panes/transcript/jobLogReader.ts
// and jobLogWindow.ts.

/// agent/internal/jobview/output_page.go jobOutputPageMaxBytes: the largest page the hub serves.
let jobOutputPageMaxBytes = 65536

/// The encodings agent/internal/jobview/output_page.go EncodeRawOutputBytes writes:
/// valid UTF-8 as text, anything else as standard base64.
private let utf8Encoding = "utf8"
private let base64Encoding = "base64"

/// One page of a job's output, its bounds checked and its bytes decoded.
public struct JobOutputBytes: Hashable, Sendable {
    /// The lifetime byte offset of `bytes`.
    public var offsetBytes: Int
    public var bytes: [UInt8]
    /// Every byte the job has written.
    public var totalBytes: Int
    /// Bytes before this offset were pruned and can never be read.
    public var retainedStartBytes: Int
}

/// Validates a page's bounds and bytes together, or nil: the counts must be
/// coherent and the data must decode to exactly `bytesReturned` bytes.
func decodeJobOutputPage(_ page: JobOutputPage) -> JobOutputBytes? {
    let (offset, count, total, retained) = (page.offsetBytes, page.bytesReturned, page.totalBytes, page.retainedStartBytes)
    guard offset >= 0, count >= 0, total >= 0, retained >= 0 else { return nil }
    guard retained <= offset, offset <= total, count <= total - offset, count <= jobOutputPageMaxBytes else { return nil }
    let bytes: [UInt8]?
    switch page.encoding {
    case utf8Encoding:
        // Bound the untrusted text before measuring it.
        bytes = page.data.utf16.count > jobOutputPageMaxBytes ? nil : Array(page.data.utf8)
    case base64Encoding:
        bytes = decodeCanonicalBase64(page.data, count: count)
    default:
        bytes = nil
    }
    guard let bytes, bytes.count == count else { return nil }
    return JobOutputBytes(offsetBytes: offset, bytes: bytes, totalBytes: total, retainedStartBytes: retained)
}

private let base64Alphabet = Array("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/".utf8)
private let base64Values: [UInt8: Int] = Dictionary(uniqueKeysWithValues: base64Alphabet.enumerated().map { ($1, $0) })

/// Standard base64 of exactly `count` bytes, padded, with zero pad bits, or nil.
private func decodeCanonicalBase64(_ text: String, count: Int) -> [UInt8]? {
    let data = Array(text.utf8)
    guard data.count == 4 * ((count + 2) / 3) else { return nil }
    var bytes: [UInt8] = []
    bytes.reserveCapacity(count)
    var at = 0
    while at < data.count {
        let remaining = min(3, count - bytes.count)
        guard let a = base64Values[data[at]], let b = base64Values[data[at + 1]] else { return nil }
        let c = remaining > 1 ? base64Values[data[at + 2]] : 0
        let d = remaining > 2 ? base64Values[data[at + 3]] : 0
        guard let c, let d else { return nil }
        if remaining == 1, data[at + 2] != UInt8(ascii: "=") || data[at + 3] != UInt8(ascii: "=") || b & 15 != 0 {
            return nil
        }
        if remaining == 2, data[at + 3] != UInt8(ascii: "=") || c & 3 != 0 { return nil }
        bytes.append(UInt8((a << 2) | (b >> 4)))
        if remaining > 1 { bytes.append(UInt8(((b << 4) & 0xff) | (c >> 2))) }
        if remaining > 2 { bytes.append(UInt8(((c << 6) & 0xff) | d)) }
        at += 4
    }
    return bytes
}

/// Walks `bytes` as UTF-8, one scalar at a time with the byte span it came
/// from. A malformed sequence becomes U+FFFD covering the bytes it consumed,
/// so a later contiguous page can repair a split scalar without losing bytes.
/// Returning false from `emit` stops after that scalar.
func forEachJobOutputScalar(_ bytes: [UInt8], _ emit: (Character, Range<Int>) -> Bool) {
    var offset = 0
    while offset < bytes.count {
        let start = offset
        let lead = bytes[offset]
        offset += 1
        if lead < 0x80 {
            if !emit(Character(Unicode.Scalar(lead)), start..<offset) { return }
            continue
        }
        let width = (0xc2...0xdf).contains(lead) ? 2 : (0xe0...0xef).contains(lead) ? 3 : (0xf0...0xf4).contains(lead) ? 4 : 0
        var point = UInt32(lead & (width == 2 ? 0x1f : width == 3 ? 0x0f : 0x07))
        var index = 1
        while index < width, offset < bytes.count {
            let next = bytes[offset]
            if next < 0x80 || next > 0xbf { break }
            if index == 1,
                (lead == 0xe0 && next < 0xa0) || (lead == 0xed && next > 0x9f) || (lead == 0xf0 && next < 0x90)
                    || (lead == 0xf4 && next > 0x8f)
            {
                break
            }
            point = (point << 6) | UInt32(next & 0x3f)
            offset += 1
            index += 1
        }
        let scalar = width > 0 && offset - start == width ? Unicode.Scalar(point) : nil
        if !emit(Character(scalar ?? "\u{FFFD}"), start..<offset) { return }
    }
}

/// The text of `bytes`, with malformed sequences as U+FFFD.
public func decodeJobOutputText(_ bytes: [UInt8]) -> String {
    var text = ""
    forEachJobOutputScalar(bytes) { character, _ in
        text.append(character)
        return true
    }
    return text
}

/// The bounds a typed `jobOutputPruned` refusal names, when coherent.
func jobOutputPrunedBounds(_ error: any Error) -> (retainedStartBytes: Int, totalBytes: Int)? {
    guard let wire = error as? WireCallError, wire.hasInfo(.jobOutputPruned), let data = wire.data,
        let bounds = try? JSONDecoder().decode(JobOutputPrunedErrorData.self, from: JSONEncoder().encode(data)),
        bounds.retainedStartBytes >= 0, bounds.totalBytes >= 0, bounds.retainedStartBytes <= bounds.totalBytes
    else { return nil }
    return (bounds.retainedStartBytes, bounds.totalBytes)
}

/// What a job's output view shows.
public enum JobOutputState: Hashable, Sendable {
    /// Nothing read yet.
    case reading
    /// No readable page: the read failed or answered malformed.
    case failed
    case read(JobOutputWindow)
}

/// A contiguous run of a job's output bytes.
public struct JobOutputSpan: Hashable, Sendable {
    /// The lifetime byte offset of `bytes`.
    public var offsetBytes: Int
    public var bytes: [UInt8]

    public var endBytes: Int { offsetBytes + bytes.count }
    public var text: String { decodeJobOutputText(bytes) }
}

/// What is loaded of a job's output, and what bounds the job reported.
/// `offsetBytes` and `bytes` are the run that ends at the newest tail read;
/// older pages that touch it are joined to it. Older pages separated from it
/// by output that is not loaded are `earlier`.
public struct JobOutputWindow: Hashable, Sendable {
    public var offsetBytes: Int
    public var bytes: [UInt8]
    public var totalBytes: Int
    public var retainedStartBytes: Int
    /// Older output loaded before a stretch that is not loaded, or nil.
    public var earlier: JobOutputSpan?

    public var text: String { decodeJobOutputText(bytes) }
    /// Older output exists before everything loaded and can still be read.
    public var hasOlder: Bool { (earlier?.offsetBytes ?? offsetBytes) > retainedStartBytes }
    /// Output was pruned before anything this window can reach.
    public var pruned: Bool { retainedStartBytes > 0 }
}

/// The two windows a job's output is held in, after the web's jobLogWindow.ts:
/// `live` follows the tail and keeps its newest bytes; `older` holds pages
/// read backwards and keeps its oldest bytes. Each is bounded on its own, so
/// a tail read never trims away pages the person just loaded.
struct JobOutputWindows: Hashable, Sendable {
    var older: JobOutputSpan?
    var live: JobOutputSpan?
    var totalBytes = 0
    var retainedStartBytes = 0

    /// The first byte loaded in either window.
    var earliestOffset: Int? { older?.offsetBytes ?? live?.offsetBytes }

    /// Joins a tail page to the live window when they touch and agree on
    /// every shared byte; otherwise the page replaces it. An older window the
    /// page contradicts is dropped.
    mutating func applyTail(_ page: JobOutputBytes, limit: Int) {
        reconcile(page)
        let span = JobOutputSpan(offsetBytes: page.offsetBytes, bytes: page.bytes)
        var merged = live.flatMap { Self.join($0, span) } ?? span
        if merged.bytes.count > limit {
            let cut = merged.bytes.count - limit
            merged.bytes.removeFirst(cut)
            merged.offsetBytes += cut
        }
        live = merged
        if let older, !Self.agree(older, merged) { self.older = nil }
    }

    /// Prepends a page read backwards to the older window, keeping its
    /// oldest `limit` bytes.
    mutating func applyOlder(_ page: JobOutputBytes, limit: Int) {
        reconcile(page)
        let span = JobOutputSpan(offsetBytes: page.offsetBytes, bytes: page.bytes)
        var merged = older.flatMap { Self.join($0, span) } ?? span
        if merged.bytes.count > limit { merged.bytes.removeLast(merged.bytes.count - limit) }
        older = merged
    }

    /// Takes newer bounds; a job's total and retained floor never move back.
    mutating func reconcile(retainedStartBytes: Int, totalBytes: Int) {
        self.totalBytes = max(self.totalBytes, totalBytes)
        self.retainedStartBytes = max(self.retainedStartBytes, retainedStartBytes)
    }

    private mutating func reconcile(_ page: JobOutputBytes) {
        reconcile(retainedStartBytes: page.retainedStartBytes, totalBytes: page.totalBytes)
    }

    /// Two spans agree when every byte they share is equal; disjoint spans agree.
    static func agree(_ a: JobOutputSpan, _ b: JobOutputSpan) -> Bool {
        let start = max(a.offsetBytes, b.offsetBytes)
        let end = min(a.endBytes, b.endBytes)
        guard start < end else { return true }
        return (start..<end).allSatisfy { a.bytes[$0 - a.offsetBytes] == b.bytes[$0 - b.offsetBytes] }
    }

    /// The union of two spans that touch and agree on every shared byte, or nil.
    static func join(_ a: JobOutputSpan, _ b: JobOutputSpan) -> JobOutputSpan? {
        guard b.offsetBytes <= a.endBytes, b.endBytes >= a.offsetBytes, agree(a, b) else { return nil }
        let start = min(a.offsetBytes, b.offsetBytes)
        var bytes = [UInt8](repeating: 0, count: max(a.endBytes, b.endBytes) - start)
        bytes.replaceSubrange((a.offsetBytes - start)..<(a.endBytes - start), with: a.bytes)
        bytes.replaceSubrange((b.offsetBytes - start)..<(b.endBytes - start), with: b.bytes)
        return JobOutputSpan(offsetBytes: start, bytes: bytes)
    }

    /// What the view shows: the live run, joined to the older window when
    /// they touch.
    var presented: JobOutputWindow? {
        guard let newest = live ?? older else { return nil }
        var run = newest
        var earlier: JobOutputSpan?
        if let older, live != nil {
            if let joined = Self.join(older, newest) { run = joined } else { earlier = older }
        }
        return JobOutputWindow(
            offsetBytes: run.offsetBytes, bytes: run.bytes, totalBytes: totalBytes,
            retainedStartBytes: retainedStartBytes, earlier: earlier
        )
    }
}

/// One shell job's output: its tail read when shown, reread whenever the job
/// wrote more or changed state, and every two seconds while it runs and is on
/// screen. Older output pages backwards from the window's start until the
/// retained floor; a pruned refusal moves that floor. Reads go through the
/// session that owns the job, never the coordinator.
@MainActor
@Observable
public final class JobOutputStore {
    public let ownerRef: String
    public let jobId: String
    public private(set) var output: JobOutputState = .reading
    /// The newest read failed while an earlier window stays on screen.
    public private(set) var failure: ActivityFailure?

    /// How often a running job on screen rereads its tail: the hub announces
    /// a job's start and end but nothing as it writes.
    public static let rereadInterval: Duration = .seconds(2)
    /// The most output each window holds: the live window keeps its newest
    /// bytes, the older window its oldest.
    public static let windowLimitBytes = 512 * 1024

    @ObservationIgnored private var windows = JobOutputWindows()
    @ObservationIgnored private let hub: any ActivityHub
    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored private var job: JobActivityJob?
    @ObservationIgnored private var inFront = false
    @ObservationIgnored private var tailRead: Task<Void, Never>?
    @ObservationIgnored private var tailAgain = false
    /// Tail reads that failed in a row, for the retry backoff.
    @ObservationIgnored private var tailFailures = 0
    @ObservationIgnored private var poll: Task<Void, Never>?
    @ObservationIgnored private var olderRead: Task<Void, Never>?
    @ObservationIgnored private var closed = false

    public init(hub: any ActivityHub, clock: any SessionClock, ownerRef: String, jobId: String) {
        self.hub = hub
        self.clock = clock
        self.ownerRef = ownerRef
        self.jobId = jobId
    }

    /// The job as the activity list reads it, when still loaded. New output or
    /// a new state rereads the tail; without metadata the log still loads and
    /// follows its output while it is on screen.
    public func update(_ job: JobActivityJob?, inFront: Bool) {
        guard !closed else { return }
        if let job {
            guard job.ownerRef == ownerRef, job.jobId == jobId else { return }
        }
        let previous = self.job
        let wasFront = self.inFront
        if let job { self.job = job }
        self.inFront = inFront
        let changed: Bool
        if let job {
            changed = previous != job || wasFront != inFront
        } else {
            changed = previous == nil && wasFront != inFront
        }
        if changed { readTail() }
    }

    /// Stops polling; nothing read afterward lands.
    public func close() {
        closed = true
        poll?.cancel()
        poll = nil
    }

    /// Reads the page before everything loaded, when one is retained.
    public func loadOlder() async {
        if let olderRead { return await olderRead.value }
        guard case .read(let window) = output, window.hasOlder, let before = windows.earliestOffset else { return }
        let maxBytes = min(jobOutputPageMaxBytes, before - window.retainedStartBytes)
        let task = Task { [weak self] in
            guard let self else { return }
            defer { self.olderRead = nil }
            do {
                let response = try await self.hub.call(
                    .evenerJobsOutput,
                    JobsOutputParams(ref: self.ownerRef, jobId: self.jobId, maxBytes: maxBytes, beforeBytes: before)
                )
                guard !self.closed, self.windows.earliestOffset == before else { return }
                guard let page = decodeJobOutputPage(response.data),
                    page.offsetBytes + page.bytes.count == before, page.bytes.count <= maxBytes,
                    !(page.bytes.isEmpty && before > page.retainedStartBytes)
                else {
                    self.failure = .unreadable
                    return
                }
                self.windows.applyOlder(page, limit: Self.windowLimitBytes)
                self.publish()
                self.failure = nil
            } catch {
                guard !self.closed else { return }
                if let bounds = jobOutputPrunedBounds(error), case .read(let current) = self.output,
                    bounds.retainedStartBytes >= current.retainedStartBytes, bounds.totalBytes >= current.totalBytes
                {
                    // The page was pruned while asked for: the floor moves and
                    // what is on screen stays.
                    self.windows.reconcile(retainedStartBytes: bounds.retainedStartBytes, totalBytes: bounds.totalBytes)
                    self.publish()
                    self.failure = nil
                } else {
                    self.failure = ActivityFailure(error)
                }
            }
        }
        olderRead = task
        await task.value
    }

    private func readTail() {
        poll?.cancel()
        poll = nil
        if tailRead != nil {
            tailAgain = true
            return
        }
        tailRead = Task { [weak self] in
            guard let self else { return }
            repeat {
                self.tailAgain = false
                await self.readTailOnce()
            } while self.tailAgain && !self.closed
            self.tailRead = nil
            self.schedulePoll()
        }
    }

    private func readTailOnce() async {
        let outcome: Result<JobsOutputResponse, any Error>
        do {
            // No maxBytes: the hub's default page, as the React Native client
            // reads it. Each poll rereads mostly the same bytes, so a small
            // page keeps a long job's log cheap on cellular; a job that writes
            // more than a page between polls replaces the live window instead
            // of extending it.
            outcome = .success(try await hub.call(
                .evenerJobsOutput, JobsOutputParams(ref: ownerRef, jobId: jobId)
            ))
        } catch {
            outcome = .failure(error)
        }
        guard !closed else { return }
        tailFailures += 1
        switch outcome {
        case .success(let response):
            guard let page = decodeJobOutputPage(response.data) else {
                windows = JobOutputWindows()
                output = .failed
                return
            }
            windows.applyTail(page, limit: Self.windowLimitBytes)
            publish()
            failure = nil
            tailFailures = 0
        case .failure(let error):
            // A tail already on screen stays through a failed reread.
            if case .read = output {
                failure = ActivityFailure(error)
            } else {
                output = .failed
                failure = ActivityFailure(error)
            }
        }
    }

    private func publish() {
        if let window = windows.presented { output = .read(window) }
    }

    /// A running job on screen rereads every `rereadInterval`; a finished one
    /// on screen whose last read failed retries with capped backoff.
    private func schedulePoll() {
        guard !closed, inFront else { return }
        let delay: Duration
        if let job, job.terminal {
            guard tailFailures > 0 else { return }
            delay = RetryBackoff.delay(afterFailures: tailFailures)
        } else {
            delay = Self.rereadInterval
        }
        poll = Task { [weak self, clock] in
            do {
                try await clock.sleep(for: delay)
            } catch {
                return
            }
            guard let self, !Task.isCancelled else { return }
            self.poll = nil
            self.readTail()
        }
    }
}
