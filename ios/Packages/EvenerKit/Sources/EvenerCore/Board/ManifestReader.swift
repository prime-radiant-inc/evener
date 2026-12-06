import AppWireTypes

/// Reads the hub's navigation manifest (its sources and section counts) and
/// rereads it whenever an invalidation names it. Port of `ManifestReader` in
/// `mobile-native/src/board/boardData.ts`. Invalidations that arrive during
/// a read coalesce into one follow-up read, dropped when the read already
/// returned every revision they announced.
@MainActor
final class ManifestReader {
    struct State: Equatable {
        var manifest: NavigationManifest?
        var loaded = false
        var loading = false
        var failed = false
    }

    private(set) var state = State()
    private let read: NavigationRead
    private let onChange: @MainActor () -> Void

    /// Bumped by every read and by pause, so an abandoned read's late answer
    /// is dropped.
    private var request = 0
    /// A read is owed: the first, or one an invalidation asked for that no
    /// landed read has covered yet.
    private var owed = false
    private var paused = false
    private var disposed = false
    private var generation = ""
    private var required: UInt = 0
    private var sequence: UInt = 0
    /// Invalidations seen, and the count as of the last one without a
    /// revision: only a read started after that one can cover it.
    private var invalidations = 0
    private var unversionedAt = 0

    init(read: @escaping NavigationRead, onChange: @escaping @MainActor () -> Void) {
        self.read = read
        self.onChange = onChange
    }

    func start() {
        owed = true
        drain()
    }

    /// Abandons the read in flight: a connection held through the
    /// background may never answer it.
    func pause() {
        paused = true
        guard state.loading else { return }
        request += 1
        owed = true
        publish { $0.loading = false }
    }

    /// Catches up on invalidations held while paused, and retries a read
    /// that never landed or failed. A failed read does not re-arm itself;
    /// resuming (or the Board's retry) is its retry.
    func resume() {
        paused = false
        if !state.loaded || state.failed { owed = true }
        drain()
    }

    func dispose() {
        disposed = true
        request += 1
    }

    func invalidate(_ payload: NavigationInvalidatedPayload) {
        if payload.generationId != generation {
            generation = payload.generationId
            required = 0
            sequence = 0
        }
        guard payload.sequence > sequence else { return }
        // A missed invalidation may have named the manifest, so it earns a
        // read like one with no revision.
        let gap = NavigationInvalidation.isSequenceGap(last: sequence, payload.sequence)
        sequence = payload.sequence
        let targets = NavigationInvalidation.matchingTargets(.manifest, payload.targets)
        guard !targets.isEmpty || gap else { return }
        invalidations += 1
        if gap || targets.contains(where: { !NavigationInvalidation.announcesRevision($0) }) {
            unversionedAt = invalidations
        }
        required = max(required, NavigationInvalidation.requiredRevision(.manifest, payload.targets))
        owed = true
        drain()
    }

    private func drain() {
        guard owed, !state.loading, !paused, !disposed else { return }
        owed = false
        request += 1
        let request = request
        let seen = invalidations
        publish { $0.loading = true }
        Task { await fetch(request: request, seen: seen) }
    }

    private func fetch(request: Int, seen: Int) async {
        defer { if request == self.request { drain() } }
        do {
            let response = try await read(NavigationResourceKey.manifest.readParams())
            guard request == self.request else { return }
            guard case .snapshot(let version, let graph) = try NavigationCodec.decode(.manifest, response),
                let manifest = NavigationCodec.manifest(graph)
            else { throw NavigationCodecError.invalid("manifest") }
            if seen >= unversionedAt,
                generation.isEmpty || (version.generationId == generation && version.revision >= required)
            {
                owed = false
            }
            publish {
                $0.manifest = manifest
                $0.loaded = true
                $0.loading = false
                $0.failed = false
            }
        } catch {
            guard request == self.request else { return }
            publish {
                $0.loading = false
                $0.failed = true
            }
        }
    }

    private func publish(_ change: (inout State) -> Void) {
        var next = state
        change(&next)
        guard next != state else { return }
        state = next
        onChange()
    }
}
