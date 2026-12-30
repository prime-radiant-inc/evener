# go-fixes status

## Items owned (nobody else should start these)
Order of work:
1. GO-A1
2. HB-07 (R), HB-08 (R), GO-B5 (Recipe D, but mine: puts hidden checks back in `make test`; roadmap lists CI-03 as prerequisite)
3. HB-01, HB-02, HB-03, HB-04, HB-05, HB-06 (all R)
4. GO-A2, GO-A3, GO-A4, GO-A5, GO-A6, GO-A7, GO-A8, GO-A9 (all R)
5. HB-09 (R, after HB-07)
6. GO-H2, GO-H1 (R); DF-03 (R, read-only trace first, after GO-A6)

Not mine: every other Recipe D item in lanes 8-13 (HB-10, HB-11, HB-12, HB-13, HB-14, HB-46, GO-B1..B4, GO-B6..B13) -> removals-lead.

## Log (item | PR | merged/open/stopped | net lines | note)
GO-A1 | #9389 | merged | -6 | three tests replaced by one with real child process groups; TestInterrupterTerminatesGroupsRegisteredBeforeAndAfterTheSignal is the survivor
HB-08 | #9392 | merged | -189 | hubedge, fspaths, hostlock checks are ordinary tests; the four hub ValidateLaunchPath copies are gone, survivor TestValidateLaunchPath in fspaths
HB-07 (hubcore half) | #9398 | merged | -341 | 264 checks are ordinary tests; FuzzHubcoreScenarios is gone, FuzzBuildTree and FuzzHubcorePersistFS stay; appsource half not started
Flaky boot-resume test (coordinator request) | #9413 | open | +3 | cause proven: the fake daemon ended the test before it wrote its registration; runMain does wait for its sweep and reaps the child, so no product fix
GO-A2 | #9403 | merged | -150 | strict-schema refusal table; 17 mutations each caught by a named row
Flaky boot-resume test | #9413 | merged | +3 | test fix only; the hub already waits for its resume work
DF-03 | none | stopped, needs a decision | 0 | reachable: while a daemon shuts down it publishes 'closed' and still answers turn/start and turn/queue with 'applied'; the input survives and runs in order on the next resume. Choice: keep that, or refuse. No code changed
HB-04 | #9420 | merged | -298 | quarantine refusal rows start from accepted artifacts; removed tests and survivors are listed in the PR body; about 17 single-field removals still fail nothing because another check refuses the same input
HB-01 | #9435 | merged | -58 | silence checks send a marker on the same connection; 11 mutations each caught in 5 of 5 runs
HB-05 | #9427 | merged | -198 | refusal checks look for the real relaunch; the health callback of deployRunnerForFixture stays (about 25 callers use it to drive the endpoint fixture); survivor for the removed installer test is TestInstallerPreservesSymlinkedInstallLayout, moved off the default directory
HB-06 unwatched-approval e2e | none | stopped | 0 | the planned signal (subscriber count) is inside the daemon, a separate process in that test; needs a new wire field or log line, so the 2 s sleep stays
GO-A6 | #9445 | merged | -453 | the rules are tested on the Session; seeded: accept while running, empty drain, stale drain, dropped callback errors
HB-02 | #9444 | merged | 0 | the logout test looked for a leftover key under the wrong name
- flaky TestManagerAdmissionRealToolRead | fix ready, next PR to open | open | +8 | cause: the test closes the daemon socket and read again before the hub noticed; reproduced 5 of 5 by holding the notice back; not a product bug
GO-A8 | #9455 | merged | -280 | unknown-tool row, one subtest per credential form, unique ids so -count=2 works
HB-03 | #9456 | merged | -114 | the stub worker is gone; three timeout tests run on the fake clock; the slow-upload test could not fail and now does
flaky TestManagerAdmissionRealToolRead | #9462 | merged | +8 | test race: the test closes the daemon socket itself and read before the hub noticed; forced 5 of 5; relay's retryable loss is by design, no product bug
GO-A9 | #9464 | merged | -64 | mutations: cap 1, 15, 17, a reply starts two calls, a reply starts none; each caught by all three rows
- DF-03 | none | decided by Jesse | 0 | a closing session keeps accepting messages in the short window before it exits; they are saved and seen on resume. No product change. Checking whether a test already proves the resume half
GO-H2 | #9471 | merged | +17 | e2e_isolate_home turns plugin auto-upgrade off and keeps an existing hub.toml
GO-A5 | #9472 | merged | -21 | TestInstallTakesTheInstallLock holds the lock and fails an install that never reaches for it
DF-03 | #9478 | merged | +77 | decided by Jesse: no product change; new test proves a start and a queued message accepted after close reach the model in order after a resume
GO-A4 | #9486 | merged | +12 | poll loop: four seeded bugs each failed 50 of 50; an AppWire stop that never cancels the child now fails
GO-A3 | #9488 | merged | -27 | queued sends proven parked with synctest; a missing re-check after taking the write slot is now caught
GO-B5 | #9493 | merged | -222 | 104 hidden checks now run in make test; package now about 3 s locally
HB-06 (host edits) | #9497 | merged | -171 | replays resend the original request; seeded: replay ignored, replay loses the remnant, repair drops derived state, early token purge
HB-06 (outcomes and callbacks) | #9500 | merged | +11 | deletion that removes nothing, task page contract, control coverage from the type, manifest against its source; t.Fatal calls moved off server goroutines
HB-07 (appsource) | #9506 | merged | +22 | 46 hidden scenarios now run in make test; new fuzz target over the remote thread rewrite
Flaky relay route test | #9505 | merged | +41 | real hub bug: a later live update could be published before an earlier one while a route was replaced; no update was dropped. Red 20 of 20, green 20 of 20
GO-H1a | #9509 | merged | -75 | refusal codes, review inside a hostile Git environment, deduplicated validator, web and prepare tests
HB-09 | #9510 | merged | -14 | needs-you exclusions, exhaustive clone check, rebuild race outcome, plus a follow-up to the instructions store lock check from #9435
GO-H1b | #9515 | merged | -47 | doc link tables, own failure record, coverage script
GO-A7 | #9518 | merged | -223 | one owner for Stop; new test: Stop ends a queued turn and a goal turn (neither was covered)
Flaky local attach test | #9513 | merged | +145 | real bug: attach exited with an error, or was ended by SIGPIPE, when its peer closed while a reply was due; now exits 0
Flaky MCP cold-bind test | #9523 | merged | +6 | test race: the first request could bind the token before the second was sent; no product bug
GO-H1 follow-up fix | #9525 | merged | +16 | the doc link check crashed on a malformed escape in a fragment; red test first
Flaky client metadata test | #9529 | merged | +33 | real bug: a slow server's empty 200 after our timeout failed login as a malformed document; also fixed the same trap in the refresh-timeout test
