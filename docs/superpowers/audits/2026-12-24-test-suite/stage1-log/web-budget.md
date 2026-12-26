WB-01b | PR #9391 | merged 7b1a482e6e | net -173 lines | probe-only hub endpoint tests, setext clock limit, one real sleep; about 22 s off the CI web row, to be confirmed
WB-00 lucide icon paths | PR #9400 | enqueued | first tests/nonroot run failed Go CPU budget with no Go in the diff: execenv 19.36 s vs 12.16 (1.59x), delegatestore 3.02 vs 2.00 (1.51x), jobstore 3.30 vs 2.00 (1.65x), sandbox 6.29 vs 4.00 (1.57x); passed on one re-run
WB-00 lucide icon paths | PR #9400 | merged 643c976101 | first merge-group try dropped by race-root/hub-3: TestBrowserSignInSurvivesHubRestart, WalkDir over a live hub's state hit a vanished SQLite -shm file (test race, unrelated)
WB-01a part 1 | PR #9418 | merged 1ac03246d6 | net +10 test lines, about 17 s of real sleeps removed
WB-00 jsdom 31 | PR #9415 | merged 536cf2ffb7 | net +35 lines without the lockfile (-131 with it) | Go CPU budget false alarm again, no Go in diff: execenv 19.31 s vs 12.16 (1.59x), jobstore 3.05 vs 2.00 (1.53x), sandbox 6.23 vs 4.00 (1.56x); merged main to pick up #9410
WB-01a part 2 | PR #9432 | merged 62fd750677 | net -49 lines
FINAL comparison collected 2026-12-25 06:54 UTC: 61 jsdom 31 rows, 03:20-06:31 UTC, median 508 s, worst 628 s; no budget change made, waiting on a decision
