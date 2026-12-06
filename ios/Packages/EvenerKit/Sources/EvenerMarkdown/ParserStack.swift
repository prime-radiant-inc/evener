import Foundation

/// Gives the Markdown parser a stack deep enough for the tree it is about
/// to build.
///
/// swift-markdown converts the parser's tree, and later frees it, by
/// recursing once per level. A few hundred levels overflow the half
/// megabyte a task's thread has, which would crash the app each time that
/// reply is parsed. `NestingLimit` says how deep a source can go; this runs
/// the parse where that many frames fit.
enum ParserStack {
    /// Stack one level of the tree costs. Measured at about 1.7 KB in a
    /// debug build, where frames are largest; `ParserStackTests` holds the
    /// parser to this figure.
    static let bytesPerLevel = 2048

    /// Stack kept back for the frames around the recursion.
    static let reserve = 96 << 10

    /// The largest stack made. It fits `NestingLimit.maxInlineDelimiters`
    /// levels of inline nesting inside some 25,000 levels of containers.
    /// A source that could nest deeper is not parsed.
    static let largest = 256 << 20

    static func bytes(forLevels levels: Int) -> Int {
        levels * bytesPerLevel + reserve
    }

    /// Runs `body` where `levels` nested parser frames fit: on this thread
    /// when its stack has the room, otherwise on a thread made for the
    /// purpose, waiting for it. Returns nil, without running `body`, when
    /// no stack that large can be had.
    static func run<T>(levels: Int, _ body: () -> T) -> T? {
        let needed = bytes(forLevels: levels)
        if needed <= remainingBytes { return body() }
        guard needed <= largest else { return nil }

        var result: T?
        let started = withoutActuallyEscaping(body) { body in
            // `result` is written on the new thread and read here only after
            // `pthread_join` returns, so the two never touch it at once.
            let job = Unmanaged.passRetained(Job { result = body() })
            var attributes = pthread_attr_t()
            pthread_attr_init(&attributes)
            defer { pthread_attr_destroy(&attributes) }
            let page = Int(getpagesize())
            let size = (needed + page - 1) / page * page
            // The caller waits on the thread, so it works at the caller's priority.
            guard pthread_attr_setstacksize(&attributes, size) == 0,
                pthread_attr_set_qos_class_np(&attributes, qos_class_self(), 0) == 0
            else {
                job.release()
                return false
            }
            var thread: pthread_t?
            let status = pthread_create(&thread, &attributes, { context in
                Unmanaged<Job>.fromOpaque(context).takeRetainedValue().body()
                return nil
            }, job.toOpaque())
            guard status == 0, let thread else {
                job.release()
                return false
            }
            pthread_join(thread, nil)
            return true
        }
        return started ? result : nil
    }

    private final class Job {
        let body: () -> Void
        init(_ body: @escaping () -> Void) { self.body = body }
    }

    /// The stack left below the current frame on this thread.
    static var remainingBytes: Int {
        let thread = pthread_self()
        // The stack grows down from its address.
        let lowest = UInt(bitPattern: pthread_get_stackaddr_np(thread)) - UInt(pthread_get_stacksize_np(thread))
        var marker = 0
        let here = withUnsafeMutablePointer(to: &marker) { UInt(bitPattern: $0) }
        return here > lowest ? Int(here - lowest) : 0
    }
}
