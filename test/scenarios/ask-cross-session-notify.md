# See a question from another session

Keep session B open while A asks a question. Check the hub's
attention list, the sidebar, the tab title, the favicon, and the
desktop notification request. Then compare a free-form reply request.

## Pre-state

Use a fresh [disposable hub](../../docs/developing-evener/agentic-testing.md#use-another-provider)
with a tool-capable provider. Live use requires explicit opt-in and
test credentials. Use one tab in a disposable desktop profile with
Web Locks available. For coverage without a browser or provider,
run the notification and preference tests in the installed frontend.

```bash
cd cmd/evener-hub/frontend
npm run test:unit -- /notifications/ /prefs.test.ts
```

## Steps

1. From the repository root, [start B over AppWire](../../docs/developing-evener/agentic-testing.md#starting-a-session-via-appwire)
   with empty input. Save its reference. Sign in to this test hub
   and open B. In **Settings** under **Notifications**, check that
   only **Title bar count** starts on among the four browser
   channels. Close Settings.
2. In the test tab's console, enable the favicon and desktop
   preferences. Leave the default alert scope and sound unchanged.
   Reload B once to load the preferences.

```javascript
localStorage.setItem("evener.prefs.notificationsFavicon", "1")
localStorage.setItem("evener.prefs.notificationsOs", "1")
location.reload()
```

3. In the new document, capture desktop requests without posting a
   real alert. Simulate an unfocused document. Watch the tab's
   AppWire frames. Confirm that navigation loaded successfully.

```javascript
window.__asked = []
window.Notification = class {
  static permission = "granted"
  constructor(title) { window.__asked.push(title) }
}
Object.defineProperty(document, "hasFocus", {value: () => false, configurable: true})
```

4. Establish a baseline before measuring. From the other AppWire
   connection, send B a `turn/start` asking for a short greeting
   and an ordinary final reply. Use a new `clientMutationId` and
   B's current `expectedInstanceId`. Wait for B to settle idle and
   for the watching tab to receive `evener/attention/changed` with
   a nonempty `params.changed`. If necessary, start a fresh session
   and wait for its idle update. Record the title and clear
   `window.__asked.length` to zero. Keep B in view.
5. Start A in its own directory. Ask the model to call `ask_user`
   once with header **Database** and options **SQLite** and
   **Postgres**. On `thread/read` with A's `ref` and `includeTurns: true`,
   wait up to two minutes for `result.thread.status.type` of
   `awaiting` with `result.thread.evener.askPending` true. Check the
   recorded question. If the model never asked, record the missing
   precondition.
6. Watch for A's `needs_you` update with `askPending: true`.
   From the other connection, call `evener/navigation/read` twice
   with the following parameters, one object per request. Allow
   the hub and tab to catch up. Record any timeout after 30 seconds.

```json
{"representationVersion":3,"resource":"section","section":"needs_you","offset":0,"limit":50}
```

```json
{"representationVersion":3,"resource":"manifest"}
```

## Expected

- In the section snapshot, find a `session` entity under
  `result.data.entities` whose `value.ref` matches A. Check
  `value.state` for `awaiting` and `value.ask_pending` for true.
  Read `result.data.metadata.attentionSummary` in the manifest.
- Select **All** and expand **Needs you** in Sessions. Find A while
  B stays open. The title prefix should show `needsYou + error`.
  With no errors, the favicon should have an amber dot. Inspect
  the decoded `link[rel="icon"]` URL for `#e0af68`.
- Expect one new entry in `window.__asked` for A. Compare
  `evener · ` followed by the change's title or, if empty, its
  `threadId`. The stub checks the browser's request. It cannot
  verify delivery by the operating system.
- Leave A pending. Repeat with a new session C. Ask the model
  to request a color in prose through `communicate` with
  `next="send_and_await_answer"`. Verify `awaitingAnswer: true`
  without a pending structured question. Expect another title
  count increment and a desktop request for C. The default
  **Alert for** scope includes reply requests.

A missing entry on the wire points to a different failure from
a stale sidebar or a missing desktop request. Record the first
disagreement.

## Sharp edges

The [notification engine](../../cmd/evener-hub/frontend/src/notifications/index.ts)
uses the first nonempty change list as a silent baseline. A
manifest alone can update counts without establishing it. After
a reconnect the engine can also absorb a change silently. Restart
the check after a reconnect or reload. Another tab can hold the
notification lock. Check the test profile before diagnosing a
missing alert.

## Cleanup

Close the test profile to discard the overrides. Shut down every
session you started with `thread/shutdown`. Wait for confirmation,
close the socket, and [clean up the hub](../../docs/developing-evener/agentic-testing.md#cleanup-recipe).
