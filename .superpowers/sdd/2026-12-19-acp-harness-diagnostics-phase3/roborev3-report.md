# RoboRev round 3: resume diagnostic lost across reconnect

Verdict: CONFIRMED (Medium).

## Evidence
- Resume reconnects before sending: appwire-client/typescript/client.ts:477-481 (resumeThread closes the socket via handleSocketLoss/socket.close) then awaits `connected` before the RPC.
- The reconnect disposes the sender: mobile-native/src/screens.tsx:871 builds controls only while `connected`; deps at screens.tsx:977-990 include `connected`; cleanup `useEffect(() => () => controls?.dispose(), [controls])` at screens.tsx:1011.
- Catch returns early: sessionControls.ts `run` catch calls `this.ends(failure, kind)`; ends() returns true when `this.disposed` (sessionControls.ts ends(), disposed branch), so the publish carrying `harnessDiagnostic` (was line 754-759) never ran. The disposed instance's own record has no listeners and the replacement never sees it.

## Fix
The session entry's shared facts (`sessionFacts`, owned per hub+thread by the entry) now hold the last resume refusal (`resumeRefusal` / `recordResumeRefusal`). `run` clears it when a resume starts (retry) and records it in the catch before `ends()`. New SessionControls seed from it and live ones update through the existing session watch. Non-resume failures never record or show a diagnostic.

## Tests
- RED: `npx vitest run src/ConversationScreen.notesAndBottomBar.test.tsx -t "refused after the transport"` failed at `hasTestID(tree, "resume-harness-diagnostic")` expected true, got false.
- GREEN: same file plus src/sessionControls.test.ts: 184 passed. src/session, src/ConversationScreen*, src/queuedMessageControls: 76 files, 1785 tests passed.
- `npm run check` and `npm run lint` clean.
- Test: press Resume, rebind the screen through reconnecting then ready while the request is out, reject with a diagnostic WireError, assert the diagnostic test id renders; a retry clears it.
