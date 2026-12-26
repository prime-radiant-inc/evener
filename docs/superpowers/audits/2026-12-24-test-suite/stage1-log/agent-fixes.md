DF-01 | #9395 | merged (526f9fc102) | net +4 | sandbox-policy fixtures use the resolved temp path; they failed on macOS before, pass after
AP-A4 part 1 (start/restore fault points, web fetch faults, adopt refusals) | #9399 | merged (18abda8eeb) | net +230 | 26 seeded bugs: 20 missed on main, 0 missed after. register_minimal_tools skipped: only a test-only flag reaches it
AP-A4 (part 2, client mutation snapshot validator) | #9411 | merged 36bfa76cd9 | net -168 | one-field-at-a-time refusal table; 32 seeded bugs caught (old tests missed 24)
AP-A2 parts a and c (session tools, repair, transcript paging, drain tests, bundled skills) | #9414 | merged 8567ef180a | net -73 | 17 seeded bugs caught
AS-04 (events, provenance, task store, transcript, schema) | #9428 | merged df8269ec98 | net +65 | 10 seeded bugs caught
AP-A2 part b (delegates, jobs, watches) | #9426 | merged 14cfec35dd | net -149 | 31 seeded bugs caught
AP-A1 part b (turn requests) | #9440 | merged 045f21a722 | net -236 | 6 seeded bugs caught
AP-A1 part c (plugins, hooks, usage, shell tools) | #9441 | merged c2bbdde2d2 | net -64 | 22 of 23 seeded bugs caught; the other is equivalent (SetModel has a second closed check)
AP-A3 (attention, questions, escalations) | #9443 | merged 34e9bfa55d | net -204 | every seeded bug caught
AS-03 (execenv) | #9452 | merged b413daa39e | net -24 | every seeded bug caught
AS-01 (hooks, install lock, delegate journal, digest, breaker) | #9453 | merged 627e1c026f | net -206 | 13 seeded bugs caught; dropped once by an unrelated hub test
Extra: smaller buffers in execenv allocation tests (CPU budget failure seen on #9457) | #9465 | merged cde0f718ec | net +4 | 3 seeded bugs caught
AS-02 (MCP and code mode) | #9457 | merged aa5c077fc1 | net -16 | 15 of 16 seeded bugs caught; the other is redundant
Extra: cheaper response limit tests in protocolhttp (CPU budget failure seen on #9483) | #9485 | merged b91d20aa52 | net +17 | 6 seeded bugs caught
delegate report binding race | #9496 | merged 857f1de646 | +20 | binder no longer writes the child's config; red 6/6 on main, 4 seeds caught
session config read during live setting changes | #9503 | merged 0febfbbe6a | +170 (about 30 production) | all racing pairs red 4/4 on old code, 0 after; sandbox cases use the fake backend
sandbox test CPU | #9521 | merged b4223ad0a2 | +76, tests only | git starts 497 to 249; CI CPU 2.96 and 3.62 s after, median 4.81 s before; seeds unchanged
