# Client host protocol

The simulator (Go) drives real client code (web, Expo, iPhone) that runs in a separate **client host**
process. The two are in lockstep: the simulator writes one request line, the host runs the client until
it has nothing left to do at the current instant, and answers with exactly one response line. Nothing in
the host may read the real clock, real randomness, the network or the disk, so the same request
sequence always yields the same response sequence, byte for byte.

One host process holds many clients at once and is reused across runs (`reset` between runs).
Requests and responses are single-line JSON on stdin/stdout. Diagnostics go to stderr.

## Requests

Every request that names a `client` may also carry `now` (ms); the client's clock moves there first. Time never
runs backwards for a client. Fields marked * are optional.

| op | fields | meaning |
|---|---|---|
| `hello` | | returns `{kind, version, capabilities}` |
| `reset` | `seed` | forget every client and every storage profile; reseed randomness |
| `boot` | `client`, `profile`, `now`, `url`, `token`*, `options`* | start a fresh client instance (new page load / new app launch). `profile` names durable storage (IndexedDB, localStorage, SQLite, files, keychain) that survives kills. Several clients may share one profile (browser tabs); a phone profile runs one app at a time. |
| `kill` | `client`, `mode` | `crash`: the instance vanishes; only committed storage survives, an open transaction does not. `close`: orderly page close / app termination (pagehide etc. fire first). Its sockets get no `ws.close` effect: the simulator drops them. |
| `arm` | `client`, `crashAfterTasks`* or `crashAfterSteps`* | the next request to `client` crashes it after that many tasks (0 = before the first), or right after that many steps (from 1). A step is one thing that leaves the client: a network effect, a storage write, a committed transaction. Steps reach states inside one task, such as a message committed to the outbox whose draft is not yet cleared. Without a count, disarms. |
| `advance` | `client`, `now` | set the clock to `now` and run every timer due |
| `visibility` | `client`, `state` | `hidden`, `visible`, `frozen` (a frozen client runs nothing until visible), `offline`, `online`. A phone app in the background keeps its sockets but no timers or frames, and `offline`/`online` tell it nothing: it learns from its socket. |
| `ws` | `client`, `conn`, `event`, `data`*, `code`*, `reason`* | WebSocket event for connection `conn`: `open`, `message` (text frame), `close`, `error` |
| `http` | `client`, `req`, `status`, `headers`, `body` (base64), `error`* | completes a fetch |
| `storage` | `profile`, `fault`, `ms`* | arm a storage fault: `quota` (writes fail), `abort-next-tx`, `open` (opening the database fails), `slow` (commits take up to `ms`; IndexedDB only, a phone's SQLite calls are synchronous), `none` |
| `act` | `client`, `action` | one user-level action, below. `result` says whether the UI offered and took it. |
| `view` | `client` | what the user can see now, below |
| `screen` | `client` | what the last `survey` action read everywhere on the page, below |
| `debug` | `on`* | send console output and stacks to stderr |
| `memory` | | collects garbage and returns `{heap, rss}` in MB; a diagnostic, never part of a replayed script |

`options` for the web client: `width`, `height` (under 900 wide is the phone layout), `path` (address to open,
e.g. `/s/local%3Aabc`), `secure`, `pointer`, `colorScheme`. For the Expo client: `width`, `height`, `fontScale`,
`colorScheme`, and `paired` (false starts at the pairing screen; otherwise the first launch on a profile finds the hub
at `url` with `token` already saved, as after pairing).

Every response: `{"ok":bool,"error":string?,"result":any?,"effects":[...],"nextTimer":ms|null,"uncaught":[string]}`
plus, when they apply:

| field | meaning |
|---|---|
| `tasks`, `steps` | how many tasks and steps the request ran: the ranges of useful `crashAfterTasks` and `crashAfterSteps` values for the same request |
| `crashed` | the armed crash happened; the client is gone and `result` is absent |
| `wake` | `{client: ms}`: other clients of the same profile that now have work (a storage event, a broadcast, a lock); send them `advance` |
| `acts` | `[{act, taken, reason?}]`: ends of actions that had answered `pending` |

`effects`, in the order the client caused them:
`{"t":"ws.connect","conn","url","protocols","token"?}`, `{"t":"ws.send","conn","data"}`,
`{"t":"ws.close","conn","code","reason"}`,
`{"t":"http","req","method","url","headers","body"}` (body base64), `{"t":"http.abort","req"}`,
`{"t":"reload"}` (the client asked for a page reload), `{"t":"navigate","url"}`, `{"t":"open","url"}` (a new tab),
`{"t":"close"}`, `{"t":"beacon","url"}`. `token` is what the client authenticates with, a page's cookie or a phone's
`Authorization` header. An effect of a client other than the addressed one carries `client`.
`conn` and `req` ids are unique across clients and boots. After `ws.close` the client still waits for the `close`
event, as a socket does. A `ws` or `http` request for a connection the client no longer holds answers
`{"delivered":false}`.

`uncaught` holds uncaught errors and unhandled rejections of the client, and `livelock: ...` when one instant ran
200,000 tasks without settling. Any entry is a finding.

## User actions (`act`)

An action operates the real controls. It answers `{"taken":true}`, or `{"taken":false,"reason"}` when the control is
missing, hidden or disabled, or when the app declined a send, left the text in the composer and said why. Some actions
have to wait: starting a session resolves the launch settings first, and Stop is disabled for a moment where Send just
stood. They answer `{"taken":false,"pending":true,"act":id}` and end in `acts` of a later response. No other action of
any client in any host has the same `id`. A new action abandons a pending one, as a person moving on would.

`{"do":"start","text","images":[{"name","bytes"}],"host","cwd","model"}` start a session with a first message; without
`text` it presses Start for what the form already holds. `host` is the machine to run on, `local` for the hub's own; an
offline one is refused
`{"do":"open","session":ref}` open a session; `{"do":"leave"}` go back
`{"do":"send","text","images","mode":"auto|queue|steer"}` compose and submit in the open session. `auto` and `queue` press the one
Send control, which queues while a turn runs; `steer` presses Steer.
`{"do":"draft","text","images"}` compose without sending
`{"do":"stop"}` press Stop
`{"do":"answer","answers":[label | [labels] | {"text"}]}` answer the pending questions in order (or an object by
question key) and submit
`{"do":"edit-pending","key","text"}`, `{"do":"remove-pending","key"}`, `{"do":"retry-pending","key"}`,
`{"do":"steer-pending","key"}` press the control of a pending row; `key` is the row's `key` in `view`
`{"do":"rename","session","title"}`, `{"do":"archive","session"}` (toggles), `{"do":"clear"}`, `{"do":"load-older"}`
`{"do":"press","testid" | "label"}` press any other visible control; while the phone shows a dialog, one of its buttons
`{"do":"survey","of":[region]?}` open everything there is to open, read it for `screen`, and close it again; see Screen

The Expo app on Android differs where the app does. It offers no Rename (`taken:false`). It has no Steer beside Send:
`steer` queues the message and then presses its Steer now. `leave` is the Back button. `cwd` must be a recent project or
lie under home or under the last project's parent, since folders are only reachable by browsing. A dialog refuses every
action but `press` and `leave`, and the view names it in `dialog`.

Each action must go through the same store / controller entry point the UI component calls, including
any guard the component applies (a disabled Send must report `taken:false`, not bypass the guard).

## View (`view`)

```json
{"connected":true,"phase":"idle|connecting|ready|reconnecting|closed","path":"/s/...",
 "toasts":[string]?,"dialog":{"title","buttons"}?,
 "sessions":[{"ref","title","status","needsYou":bool,"unread":bool?}],
 "starting":{"draft":{"text","images"},"canStart":bool,"error":string?}?,
 "open":{"ref","title","status","loading":bool,"error":string?,
   "rows":[{"key","kind":"user|assistant|tool|reasoning|steering|system|error|...","text","images":[sha],"status","turn",
            "mutation"?,"tool"?,"call"?,"output"?,"error"?,"summary"?,"group"?,"partial"?,"offScreen"?}],
   "pending":[{"key","text","images":[sha],"state":"queued|sending|held|waiting|uncertain|canceled|failed|orphaned",
               "kind"?,"caption","controls":[string]}],
   "questions":[{"batch","questions":[{"key","header","question","options"}]}],
   "draft":{"text","images":[sha]},
   "canSend":bool,"canSteer":bool,"canStop":bool,"hasOlder":bool}}
```

`path` is the page's address on the web and the front screen's route name on the phone.
`rows` + `pending` is exactly what the transcript renders, in render order, computed with the
client's own selectors/projections - never recomputed by the harness. `offScreen` marks rows the virtual list
holds but has not mounted, `partial` those whose body the client leaves out until a reader opens them. A pending row's
`kind` and `caption` are the client's own; `state` is common to all kinds: `held` is a message the client says will wait
for the next turn, or until the person sends it again. An image is named by the first 16 hex digits
of the SHA-256 of its bytes, which is also how the hub's image addresses begin. `sessions` is what the list shows; on
the phone layout an open session covers the list, so it is empty there. `panes` lists every open session pane when there is more than one.

The web and Expo views agree on `kind`, `tool`, `text`, `status`, `error` and `images` of recorded rows. `output` agrees
too unless a side is `partial`. Keys of streaming rows, `summary`, `caption` and `group` are each client's own.

## Screen (`act survey`, then `screen`)

A survey is for comparing two clients on settled data: one that lived through a run and one started a moment ago on an
empty profile. Both must have the same session open and the same size. It takes time and asks the hub, so it always
answers `pending`; advance the clock until its end is in `acts`, then send `screen`. Without a survey since the boot,
`screen` answers only `{"page":[line]}`, the page as it stands.

A survey ends with `taken:false` when something never finished loading: `reason` names each page and what it still shows
or which answer it still lacks. It waits ten seconds for each such thing, once, and stops after six of them, so it always
ends within two minutes. `screen` has what was read all the same, loading marks included.

`screen` answers `{region: [line, ...]}`. `of` limits a survey to some regions, or to groups of them such as
`"overview"` or `"settings"`:

| web region | what it holds |
|---|---|
| `sessions` | the session list: every section, project, count, badge and row in order |
| `session` | the open conversation without its messages: header, status line, notes, waiting messages, questions, composer controls |
| `session counts` | the strip that counts agents, jobs, watches and tasks |
| `session menu` | what the session's menu offers |
| `transcript` | every message, with every tool call and notice open, from the first page to the last |
| `overview about`, `links`, `agents`, `jobs`, `watches`, `tasks` | each tab of the Overview panel, every page of it, every row open |
| `schedules` | the Schedules page |
| `settings <section>` | each Settings section that shows the hub's state, `settings hosts` among them |
| `settings <section> <view>` | the other views of a section that has several |
| `corrected` | what the page showed before the survey opened anything and no longer shows after it, as `was ...` and `now ...` |

| phone region | what it holds |
|---|---|
| `sessions` | the Board: chips, bands, pinned categories, projects with every page of them, archived sessions |
| `session` | the open conversation without its messages: header, notices, notes bar, questions, composer controls |
| `transcript`, `transcript waiting` | the messages at the level of detail in use; the whole queue when the screen shows only its start |
| `transcript full` | the messages at the fullest level, every row open |
| `session menu` | what the session's menu offers |
| `overview agents`, `jobs`, `tasks`, `files`, `notes and links`, `session info` | the pages that menu leads to |
| `settings hub`, `settings <page>` | the Hub page and the pages behind it that show the hub's state, hosts among them |
| `settings hosts <name>`, `settings providers <name>`, `settings plugins <view>` | the page of each host and provider, and the views of Plugins |
| `corrected` | as above, for the screen the survey started on |

`corrected` matters because opening something makes a client ask the hub, and the answer can repair a stale list before
it is read. On a client that was right all along it is empty.

A line is one block of text in document order: `name[state ...] (label) {tooltip} text`. The name is the test id, else
the role, else the tag (on the phone, the native view). The state is what the element says besides its text: `checked`,
`selected`, `disabled`, `busy`, `state=ended`, `kind=done` and the like. A field adds `= value`. Loading marks, retry
buttons and error notes are lines like any other. All of it is read from the rendered page; nothing is computed again.

Left out, because it belongs to one device or to the moment. Each entry hides a kind of bug, so the list stays short:

- the draft in the composer, its images, and whether Send is enabled
- what is folded, which tab is selected, scroll positions, the unread divider, the card under the pointer
- ages: a time prints as its moment, `<2026-01-01T00:00:00.000Z>`; where the page holds only an age or a running clock,
  `<ago>`, `<elapsed>` or `<now>` stands for it (ages in the session list, how long something has been running, quiet, up
  or waiting, when a watch fires next)
- notices that go away by themselves, and announcements for screen readers
- Settings sections that hold this device's own choices or cache (on the web Appearance, Input & shortcuts,
  Notifications, Clients, Storage and About; on the phone Display, In-app alerts and Hubs), the New session page, which
  remembers the last choices, and Search
- on the phone, which sessions are unread: it counts from the app's first launch

A count the client had no reason to ask for yet reads "unknown" until its tab is opened, so it is read after that.
A survey does not enter other conversations, job logs, documents, other hosts' settings or the menus of list rows. On the
web it visits other pages in the place of the conversation, which drops images from an unsent draft, as in the app. On
the phone it leaves the conversation for the Board and opens it again, and the session keeps the level of detail it had
as a choice of its own from then on. The phone must stand on the Board or in a conversation; a survey from anywhere else
is refused with `taken:false`.
