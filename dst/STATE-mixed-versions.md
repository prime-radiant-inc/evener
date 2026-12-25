# State of the search for mixed versions

Working note for whoever goes on with this branch. Delete it when its points
are taken up.

## Open, in the product

- **A queued message meets a daemon that is ending** (seed 3171723,
  `plans/open/queued-message-meets-an-ending-daemon.json`). The hub passes on
  the daemon's refusal ("retiring"). `Start` in
  `cmd/evener-hub/session_input.go` waits for the exit, resumes the session
  and tries again (`resumeAfterConfirmedRetirement`); `withSessionResume` in
  `app_session_resume.go`, which serves Queue, Steer, Clear and messages
  between sessions, only knows "session unavailable". Repair: treat the
  refusal there as `Start` does, with the same function, one more attempt and
  the same mutation id. Not started. Goes into a pull request of its own.
- **iPhone, a message sent again is nowhere for 2.5 s** (seed 3171857,
  `plans/open/resent-message-gone-until-the-second-machine-reports.json`).
  Second machine, connection cut after the message was accepted. The answer
  to the second sending is "replayed"; the phone then drops its own row, and
  reads the history only when the hub's resync comes.
- **iPhone, waiting messages are nowhere for 1 s** (seed 3171897,
  `plans/open/waiting-messages-gone-until-the-history-is-read.json`). Second
  machine. The empty list of waiting messages removes the row at once, while
  a full read of the history is still on its way. The order is read from the
  wire log; the phone's code has not been looked at.
- **Saved fallback models keep a new session from starting** (seed 3169814,
  `plans/open/saved-fallbacks-keep-a-new-session-from-starting.json`). Decided:
  leave out the ones that do not fit and say so. `revalidateModelFallbacksLocked`
  in `agent/session_init.go` can be used as it is, before
  `validateModelFallbacks` in `initSessionState`. The daemon has to be told
  whether the list comes from the settings or from the form; the hub knows it
  (`overrides.ModelFallbacks == nil` in `app_threadlifecycle.go`). Not started.

## Judged, not a defect

- Seed 3172050: the hub logs that a crashed session could not be restarted.
  Its first try reached the socket of the daemon that had just died; the
  second, one second later, started the session, and both messages ran.
  `restartUntilServed` goes on for as long as the cause may pass. The line is
  now expected. It needs stalls (`lag`) to appear.
- Seeds 3171734 and 3171754: only with stalls.

## Not finished

- The heavier weights for damaged task lists and meta files
  (`sim/feature_spoil.go`) ran for 17 seeds (from 3172500), all clean.
- Seeds from 3172200 on are free for mixed versions; that run was stopped
  before it had printed anything.
- Recall cases still to run: 3413 3414 3436 3439 3473 3485 3509 3569.
