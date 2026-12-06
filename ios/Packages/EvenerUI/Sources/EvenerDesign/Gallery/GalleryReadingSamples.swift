#if DEBUG
import EvenerMarkdown

// Invented agent output for the reading pages. It is written the way an
// agent writes: a finding, the evidence, the change, what is left.

enum ReadingSamples {
    static let longReply = """
    # The drain test is fixed

    The flake was a race between `drainJobs` and the *cleanup* hook. The hook runs on its own goroutine, so about one run in forty it finished **after** the test had already asserted. Nothing was wrong with the product code; the test was reading state it had no right to read yet.

    ## What I found

    The failing runs all share one line in the log, and the passing runs never have it:

    ```
    drain: cleanup finished after 3 of 3 jobs settled
    ```

    That ordering should be impossible. I reproduced it locally by holding the hook back with a channel, which makes the test fail every time. The original report is at https://example.com/evener/issues/842 and matches what I see.

    > The drain must not return while a cleanup is in flight.
    >
    > That sentence is from the design note for the job runner, and the code never enforced it.

    ## What changed

    1. Added a **barrier** to `drain.go`, so `Drain` waits for every cleanup it started.
    2. Rewrote the test on the *scripted* provider:
       - no network
       - no sleeps
       - one deterministic interleaving for each case
    3. Removed the retry loop, which was only ever hiding the race.

    The barrier is three lines:

    ```go
    wg.Add(1)
    go func() {
        defer wg.Done()
        cleanup(ctx, job)
    }()
    ```

    and `Drain` now ends with a wait that respects the caller's deadline, so a cleanup that hangs cannot hang the drain with it:

    ```go
    func (r *Runner) Drain(ctx context.Context) error {
        r.mu.Lock()
        jobs := append([]*Job(nil), r.running...)
        r.mu.Unlock()

        for _, job := range jobs {
            job.cancel(ErrDraining)
        }

        done := make(chan struct{})
        go func() {
            r.wg.Wait()
            close(done)
        }()

        select {
        case <-done:
            return nil
        case <-ctx.Done():
            return fmt.Errorf("drain: %d cleanups still running: %w", r.cleanupsInFlight(), ctx.Err())
        }
    }

    func (r *Runner) cleanupsInFlight() int {
        r.mu.Lock()
        defer r.mu.Unlock()
        return r.inFlight
    }

    func (r *Runner) startCleanup(ctx context.Context, job *Job) {
        r.mu.Lock()
        r.inFlight++
        r.mu.Unlock()

        r.wg.Add(1)
        go func() {
            defer r.wg.Done()
            defer r.finishCleanup()
            cleanup(ctx, job)
        }()
    }
    ```

    ## What it costs

    | Case | Before | After | Change |
    |:-----|-------:|------:|:------:|
    | `Drain` with no jobs | 180 ns | 184 ns | +2% |
    | `Drain` with 3 jobs | 41 µs | 43 µs | +5% |
    | `Drain` with a slow cleanup, which is the case the barrier exists for | 41 µs | 12 ms | waits |
    | Suite, 200 runs | 5 failures | **0 failures** | fixed |

    The slow-cleanup row is the point: before, `Drain` returned early and lied. Now it tells the truth, and the truth takes longer.

    ### Still open

    - [x] Reproduce the race locally
    - [x] Fix it and prove the fix with a failing test first
    - [ ] Run the full suite on Linux, where the scheduler is less forgiving
    - [ ] Decide whether `ErrDraining` should wrap `context.Canceled`

    ---

    Run `make test` and it should pass *every* time. If you would rather keep the retry loop as a second line of defense, say so and I will put it back behind a flag, though I would ~~not~~ advise against it.
    """

    static let streamingReply = """
    I read the three call sites. Only one of them can see a half-written draft, and it is the one the crash report points at.

    ## The cause

    `ComposerStore.save` writes the draft in two steps:

    1. the text
    2. the attachment list

    If the app is suspended between the two, the next launch loads text that names attachments the list does not have yet.

    ```swift
    func save(_ draft: Draft) throws {
        try persistence.save(draft.text, forKey: textKey)
        try persistence.save(draft.attachments, forKey: attachmentsKey)
    }
    ```

    ## The fix

    Write both in **one** value, so a save either lands whole or not at all:

    ```swift
    func save(_ draft: Draft) throws {
        try persistence.save(draft, forKey: draftKey)
    }
    ```

    | Step | Before | After |
    |:-----|:-------|:------|
    | Writes per save | 2 | 1 |
    | Can be torn | yes | no |

    I am running the composer tests now, and then the one that kills the app mid-save.
    """

    static let diff = UnifiedDiff(parsing: """
    diff --git a/Sources/EvenerCore/Runner/Drain.swift b/Sources/EvenerCore/Runner/Drain.swift
    index 3f1c2aa..9b04e17 100644
    --- a/Sources/EvenerCore/Runner/Drain.swift
    +++ b/Sources/EvenerCore/Runner/Drain.swift
    @@ -41,7 +41,11 @@ func drain(deadline: Duration) async throws
         let jobs = running
         for job in jobs {
             job.cancel(reason: .draining)
    -        Task { await cleanup(job) }
    +        cleanups.addTask { await cleanup(job) }
         }
    -    return
    +    do {
    +        try await withDeadline(deadline) { await cleanups.waitForAll() }
    +    } catch is DeadlineExceeded {
    +        throw DrainError.cleanupsStillRunning(count: cleanups.inFlight, after: deadline)
    +    }
     }
    @@ -118,3 +122,4 @@ extension Runner
         var inFlight: Int {
    -        0
    +        lock.withLock { count }
         }
    +    private let lock = Mutex<Void>(())
    diff --git a/Tests/EvenerCoreTests/DrainTests.swift b/Tests/EvenerCoreTests/DrainTests.swift
    new file mode 100644
    --- /dev/null
    +++ b/Tests/EvenerCoreTests/DrainTests.swift
    @@ -0,0 +1,10 @@
    +import Testing
    +@testable import EvenerCore
    +
    +@Test func drainWaitsForACleanupInFlight() async throws {
    +    let runner = Runner(provider: .scripted)
    +    let gate = runner.holdCleanup()
    +    async let drained: Void = runner.drain(deadline: .seconds(1))
    +    gate.open()
    +    try await drained
    +}
    """)

    static let editDiff = UnifiedDiff(
        path: "ios/Packages/EvenerKit/Sources/EvenerCore/ComposerStore.swift",
        edits: [
            DiffEdit(
                old: "    try persistence.save(draft.text, forKey: textKey)\n    try persistence.save(draft.attachments, forKey: attachmentsKey)",
                new: "    try persistence.save(draft, forKey: draftKey)"
            ),
        ]
    )

    static let testOutput = TerminalOutput(parsing: """
    \u{1b}[1m==>\u{1b}[0m swift test --filter DrainTests
    \u{1b}[90m[1/6] Compiling EvenerCore Drain.swift\u{1b}[0m
    \u{1b}[90m[6/6] Linking EvenerCoreTests\u{1b}[0m
    \u{1b}[33mwarning:\u{1b}[0m variable 'jobs' was never mutated; consider changing to 'let'
    Test Suite 'DrainTests' started at 2026-12-01 09:41:07
    \u{1b}[32m✔\u{1b}[0m drainReturnsAtOnceWithNoJobs \u{1b}[90m(0.002 seconds)\u{1b}[0m
    \u{1b}[32m✔\u{1b}[0m drainCancelsEveryRunningJob \u{1b}[90m(0.004 seconds)\u{1b}[0m
    \u{1b}[31m✘\u{1b}[0m drainWaitsForACleanupInFlight \u{1b}[90m(1.003 seconds)\u{1b}[0m
      \u{1b}[31merror:\u{1b}[0m DrainTests.swift:9: drain returned while 1 cleanup was still running
    \u{1b}[32m✔\u{1b}[0m drainRespectsItsDeadline \u{1b}[90m(1.001 seconds)\u{1b}[0m
    \u{1b}[41;37m FAIL \u{1b}[0m 1 of 4 tests failed in \u{1b}[36mEvenerCoreTests\u{1b}[0m \u{1b}[2m(2.010 seconds)\u{1b}[0m
    """)

    static let buildOutput = TerminalOutput(parsing: """
    \u{1b}[1;32m    Finished\u{1b}[0m `release` profile in 41.27s
    \u{1b}[1;32m     Running\u{1b}[0m `target/release/evener-hub --check`
    hub      \u{1b}[32mok\u{1b}[0m   listening on 127.0.0.1:7433
    provider \u{1b}[32mok\u{1b}[0m   3 models
    storage  \u{1b}[33mslow\u{1b}[0m fsync took 212ms \u{1b}[90m(expected under 50ms)\u{1b}[0m
    plugins  \u{1b}[32mok\u{1b}[0m   14 loaded
    \u{1b}[42;30m PASS \u{1b}[0m 4 checks, \u{1b}[33m1 warning\u{1b}[0m
    """)

    static let longOutput: TerminalOutput = {
        var text = "\u{1b}[1m==>\u{1b}[0m make test\n"
        for index in 1...60 {
            let name = "TestThreadStore/case_\(index)"
            text += index == 37
                ? "\u{1b}[31m--- FAIL:\u{1b}[0m \(name) \u{1b}[90m(0.21s)\u{1b}[0m\n"
                : "\u{1b}[32m--- PASS:\u{1b}[0m \(name) \u{1b}[90m(0.0\(index % 9)s)\u{1b}[0m\n"
        }
        text += "\u{1b}[31mFAIL\u{1b}[0m\tgithub.com/prime-radiant-inc/evener/hub\t4.118s\n"
        return TerminalOutput(parsing: text)
    }()
}
#endif
