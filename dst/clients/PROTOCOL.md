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
| `hello` | | returns `{kind, version, capabilities, pages}`; `pages` are the names the action `visit` knows |
| `reset` | `seed` | forget every client and every storage profile; reseed randomness |
| `boot` | `client`, `profile`, `now`, `url`, `token`*, `options`* | start a fresh client instance (new page load / new app launch). `profile` names durable storage (IndexedDB, localStorage, SQLite, files, keychain) that survives kills. Several clients may share one profile (browser tabs); a phone profile runs one app at a time. |
| `kill` | `client`, `mode` | `crash`: the instance vanishes; only committed storage survives, an open transaction does not. `close`: orderly page close / app termination (pagehide etc. fire first). Its sockets get no `ws.close` effect: the simulator drops them. |
| `hits` | | web and Android only: how often each place ran that `dstbuild -marks` marked, since the last `reset` |
| `arm` | `client`, `crashAfterTasks`* or `crashAfterSteps`* | the next request to `client` crashes it after that many tasks (0 = before the first), or right after that many steps (from 1). A step is one thing that leaves the client: a network effect, a storage write, a committed transaction. Steps reach states inside one task, such as a message committed to the outbox whose draft is not yet cleared. Without a count, disarms. |
| `advance` | `client`, `now` | set the clock to `now` and run every timer due |
| `visibility` | `client`, `state` | `hidden`, `visible`, `frozen` (a frozen client runs nothing until visible), `offline`, `online`. A phone app in the background keeps its sockets but no timers or frames, and `offline`/`online` tell it nothing: it learns from its socket. |
| `ws` | `client`, `conn`, `event`, `data`*, `code`*, `reason`* | WebSocket event for connection `conn`: `open`, `message` (text frame), `close`, `error` |
| `http` | `client`, `req`, `status`, `headers`, `body` (base64), `error`* | completes a fetch |
| `storage` | `profile`, `fault`, `ms`*, `after`* | arm a storage fault: `quota` (writes fail; a browser still removes rows), `abort-next-tx`, `open` (opening the database fails), `slow` (commits take up to `ms`; IndexedDB only, a phone's SQLite calls are synchronous), `locked` (a phone's key store does not open what is kept encrypted, such as the token), `none`. The first `after` writes still succeed; for `open`, the first `after` opens, and on a phone the first `after` accesses of any kind. |
| `act` | `client`, `action` | one user-level action, below. `result` says whether the UI offered and took it. |
| `view` | `client`, `only`* | what the user can see now, below. With `only` `listed` a host may leave out everything but `listed`. |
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
| `acts` | `[{act, taken, reason?, ref?}]`: ends of actions that had answered `pending`; `ref` is the conversation on screen at that moment |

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
On a web page it first waits for the dialog that the last one answered, or closes it.

`{"do":"start","text","images":[{"name","bytes"}],"host","cwd","model"}` start a session with a first message; without
`text` it presses Start for what the form already holds. `host` is the machine to run on, `local` for the hub's own; an
offline one is refused. A form that opens with other words, left there by an earlier start, is refused too: "the form holds an
earlier message"
`{"do":"open","session":ref}` open a session; `{"do":"leave"}` go back
`{"do":"form"}` open the new-session form as it stands (web and Expo)
`{"do":"send","text","images","mode":"auto|queue|steer"}` compose and submit in the open session. `auto` and `queue` press the one
Send control, which queues while a turn runs; `steer` presses Steer.
`{"do":"latest"}` (Expo) open the waiting messages that the list only counts and close them again; refused when one of
them is not there
`{"do":"latest"}` (web) go back to the end of the open session, with the button the page offers to a reader further up
`{"do":"draft","text","images"}` compose without sending
`{"do":"stop","session"?}` press Stop, or for a session that is not open choose it in its menu in the list
`{"do":"answer","answers":[label | [labels] | {"text"}]}` answer the pending questions in order (or an object by
question key) and submit
`{"do":"edit-pending","key","text"}`, `{"do":"remove-pending","key"}`, `{"do":"retry-pending","key"}`,
`{"do":"steer-pending","key"}` press the control of a pending row; `key` is the row's `key` in `view`
`{"do":"rename","session","title"}`, `{"do":"archive","session"}` (toggles), `{"do":"clear"}`, `{"do":"load-older"}`
`{"do":"end","session"?}` shut the session down; `{"do":"force","session"?}` (web) end its program by force;
`{"do":"delete","session"?}` delete one that has ended. The open session without a `session`
`{"do":"pin","session"?,"section"}` pin a session in the section with this name, a new one if none has it;
`{"do":"unpin","session"?}`; `{"do":"favorite","project","on"?}` keep a project, by its key, at the top of the list, with
`on:false` no longer
`{"do":"press","testid" | "label"}` press any other visible control; while the phone shows a dialog, one of its buttons
(`"strip":true` on the web: the one in the status strip over the page)
`{"do":"visit","page","more":n?}` open one of the `pages` of `hello` and leave it open: a tab of the Overview, Schedules, a
Settings section, the shared notes, the list of sessions. With `more` it then goes `n` rounds of opening what is folded and
loading what the page holds back, and leaves that open too
`{"do":"notes","text"}` write the shared note of the open session in place of what it says, and leave the field; the
client saves it some seconds later. On the web `"again":true` in place of `text` goes to the field and leaves it again, if
the panel says that the note could not be saved
`{"do":"model","model"}` change the model of the open session: `provider/model`, or the model's own name
`{"do":"effort","level"}` change its reasoning effort; an empty `level` lets go of the choice
`{"do":"approve","id"?,"choice"?}`, `{"do":"deny","id"?,"choice"?}` answer one of the `requests` of `view`, the first
without an `id`. `choice` presses the choice with that text, else the first one that allows, or refuses
`{"do":"goal","objective"}` set the goal, or clear it with an empty one; `{"do":"compact"}`
`{"do":"fork","key"?,"text"?,"again"?}` start another session from the message with this `key` in `rows`, the last one
without a key. It opens with that message as its draft; `text` is sent there instead, which is edit and resend. `again`
allows another fork when the phone does not know whether an earlier one exists
`{"do":"retry-turn","key"?}` go on after a failed answer; `key` is the failure's row
`{"do":"stop-helper","helper"?}` stop a subagent, by its session ref, the first that runs without one; `{"do":"stop-job"}`
`{"do":"survey","of":[region]?}` open everything there is to open, read it for `screen`, and close it again; see Screen

A page left open stays until something else is opened. An action on the open session first puts away what covers it, as a
person would: the Overview and the list on a narrow page, a page that took the place of the conversation, any page on the
phone. On a wide page the Overview stays beside the conversation. `open` goes to a session from anywhere.

A session that is not the open one is looked for in the list, on a narrow page for as long as the action takes. Projects
unfold on the way until one shows it, and stay unfolded. The phone has to show the Board for that; `delete` alone opens the
session instead.

A fork opens beside the original on a wide page: `path` and `open` stay on the original, the new session is in `panes`, and
`open` brings it to the front. On a narrow page and on the phone it takes the original's place.

The Expo app on Android differs where the app does. It renames only the open session. It has no Steer beside Send:
`steer` queues the message and then presses its Steer now. `leave` is the Back button. `cwd` must be a recent project or
lie under home or under the last project's parent, since folders are only reachable by browsing. The view names an
open dialog in `dialog`. An action other than `press` and `leave` first puts away the one that is open: it reads a message
and answers a question with no; it is refused when that does not work. Going back from a page that asks whether to give up
something unfinished gives it up.

Where the clients offer what changes a session, and what one of them does not offer:

| action | web | phone |
|---|---|---|
| `model`, `effort` | the line under the composer | the page the composer's model opens, else the one behind Session info; no way back to the model's own effort |
| `approve`, `deny` | a card for each request | a dock for the first request; the others wait behind it, marked `offScreen` |
| `goal` | the Overview | Session info, which has the composer send `/goal`; an unsent draft is in the way |
| `rename` | the session's menu, in the list too | Session info |
| `compact` | `/compact` in the composer, in place of a draft | Session info |
| `clear` | `/clear` in the composer, in place of a draft | the same |
| `fork` | a button on each message that starts a turn | the message's menu, or Session info without a `key` |
| `retry-turn` | not offered | the failure's row, for the last turn |
| `stop-helper` | not offered | the helper's own page, or a message that asks its coordinator |
| `stop-job` | not offered | not offered |
| `archive`, `end` | the session's menu, in the list too | the session's menu, on the Board too |
| `force` | the session's menu, in the list too | only for a program of another version, as Restart |
| `delete` | the menu of a session that has ended, in the list too | Session info of a session that has ended |
| `pin`, `unpin` | the session's menu; one that shows as pinned only offers Unpin | the page behind the open session's menu; the Board's menu has the item too, and the app throws when it is chosen on Android |
| `favorite` | the project's menu in the list | the project's menu on the Board |

These answer `taken:true` once the client took the press. What the hub makes of it shows in `view`.

Each action must go through the same store / controller entry point the UI component calls, including
any guard the component applies (a disabled Send must report `taken:false`, not bypass the guard).

## View (`view`)

```json
{"connected":true,"phase":"idle|connecting|ready|reconnecting|closed","path":"/s/...",
 "toasts":[string]?,"dialog":{"title","buttons"}?,
 "sessions":[{"ref","title","status","needsYou":bool,"unread":bool?}],
 "pins":[{"section","sessions":[ref]}]?,"projects":[{"key","name","favorite":true?}]?,
 "starting":{"draft":{"text","images"},"canStart":bool,"error":string?}?,
 "open":{"ref","title","status","loading":bool,"error":string?,
   "rows":[{"key","kind":"user|assistant|tool|reasoning|steering|system|error|...","text","images":[sha],"status","turn",
            "mutation"?,"tool"?,"call"?,"output"?,"error"?,"summary"?,"group"?,"partial"?,"offScreen"?}],
   "pending":[{"key","text","images":[sha],"state":"queued|sending|held|waiting|uncertain|canceled|failed|orphaned",
               "kind"?,"caption","controls":[string],"offScreen"?}],
   "moreQueued":n?,
   "model","effort","goal":{"objective","status"}?,
   "requests":[{"id","kind":"sandbox|harness","tool"?,"path"?,"asked"?,"mode"?,"title"?,"error"?,"choices":[string],
                "offScreen"?}],
   "questions":[{"batch","questions":[{"key","header","question","options"}]}],
   "draft":{"text","images":[sha]},
   "canSend":bool,"canSteer":bool,"canStop":bool,"hasOlder":bool},
 "pages":[name]?,"listed":{name:[key]}?,"folded":bool?,"alerts":[text]?}
```

`model` is `provider/model` as the client holds it, `effort` the chosen level, empty while the model's own applies.
`requests` are what waits for a person's permission: a `sandbox` one names the tool and the path, and `asked` when the
agent spelled the path another way; a `harness` one has a title. `choices` are the texts of the buttons that can be pressed
now, so a request whose answer is under way has none.
`path` is the page's address on the web and the front screen's route name on the phone. `pages` names the pages of `hello`
that stand open now, whoever opened them. `folded` says that a part of the listed page stands closed, so that rows can be in it. `listed` has the identities of the rows of such a page where they have one, as
the agents and jobs of a session do, without headings and folds, which come and go with what stands under them. The phone's `alerts` are the warnings that stand on its pages.
`rows` + `pending` is exactly what the transcript renders, in render order, computed with the
client's own selectors/projections - never recomputed by the harness. `offScreen` marks rows the virtual list
holds but has not mounted and, on the phone, the `moreQueued` pending ones past the first few, which its list only counts
and shows on a page of their own; the actions on a pending row work on them too. A web page draws the waiting messages and
the open questions below its last row, so not while the reader is further up: until then `pending` has the messages that
the app keeps, with `offScreen`, and `askOffScreen` says that questions wait there. One that is still `offScreen` after
`latest` is not shown. `partial` marks those whose body the client leaves out until a reader opens them. A pending row's
`kind` and `caption` are the client's own; `state` is common to all kinds: `held` is a message the client says will wait
for the next turn, or until the person sends it again. An image is named by the first 16 hex digits
of the SHA-256 of its bytes, which is also how the hub's image addresses begin. Once the client has asked for one, that
is the bytes that came; `broken:` and the digits its address promises stand for one that did not load, and `loading:` for
one still on its way, whatever the app shows in its place. The client asks with an `http` effect like for anything else, once per page load, and not at all while
the device may keep what it got (`cache-control: max-age`). `sessions` is what the list shows; on
the phone layout an open session covers the list, so it is empty there. `pins` are the sections of pinned sessions with
what the list shows in them, `projects` the projects it shows. `panes` lists every open session pane when there is more
than one.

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

`screen` answers `{region: [line, ...]}`; a region that is `null` depends on what only this device has, and is not compared. `of` limits a survey to some regions, or to groups of them such as
`"overview"` or `"settings"`.

A page that a visit left open is read first, as it stands, into `page <name>`. The survey then closes it, reads
everything else, opens it anew and reports in `corrected` what was wrong on it. `"of":["page"]` only reads what stands
open and touches nothing. To compare such a page with a new client, let that one make the same `visit` first; do it before
an `open`, which puts the page away on the phone and wherever it took the place of the conversation. With `more`, what the
page got after the visit is folded on the older client and open on the new one, so there compare what `corrected` says, or
the page's own region, which is read with everything open.

| web region | what it holds |
|---|---|
| `sessions` | the session list: every section, project, count, badge and row in order |
| `page <name>` | each page that stood open when the survey began, as it stood |
| `session` | the open conversation without its messages: header, status line, waiting messages, questions, composer controls |
| `session notes` | the shared notes |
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
| `page <name>` | the page in front when the survey began, as it stood |
| `sessions` | the Board: chips, bands, pinned categories, projects with every page of them, archived sessions |
| `session` | the open conversation without its messages: header, notices, notes bar, questions, composer controls |
| `session send` | what Send does; `null` while the phone holds messages of its own, which change it |
| `transcript`, `transcript waiting` | the messages at the level of detail in use; the whole queue when the screen shows only its start |
| `transcript full` | the messages at the fullest level, every row open |
| `session menu` | what the session's menu offers |
| `overview agents`, `jobs`, `tasks`, `files`, `notes and links`, `session info` | the pages that menu leads to |
| `settings hub`, `settings <page>` | the Hub page and the pages behind it that show the hub's state, hosts among them |
| `settings hosts <name>`, `settings providers <name>`, `settings plugins <view>` | the page of each host and provider, and the views of Plugins |
| `corrected` | as above, for the page or screen the survey started on and the one behind it |

`corrected` matters because opening something makes a client ask the hub, and the answer can repair a stale list before
it is read. On a client that was right all along it is empty.

A line is one block of text in document order: `name[state ...] (label) {tooltip} text`. The name is the test id, else
the role, else the tag (on the phone, the native view). The state is what the element says besides its text: `checked`,
`selected`, `disabled`, `busy`, `state=ended`, `kind=done` and the like. A field adds `= value`. Loading marks, retry
buttons and error notes are lines like any other. All of it is read from the rendered page; nothing is computed again.

Left out, because it belongs to one device or to the moment. Each entry hides a kind of bug, so the list stays short:

- the draft in the composer, its images, and whether Send is enabled
- waiting messages that only this device knows of: not sent yet, refused, held by Stop before they left, or unconfirmed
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
as a choice of its own from then on. The phone must stand on the Board, in a conversation or on one of the `pages`; a survey from
anywhere else is refused with `taken:false`.
