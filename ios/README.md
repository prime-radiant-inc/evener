# Evener for iPhone

The native iOS client for an Evener hub, written in Swift and SwiftUI. It
speaks AppWire to the hub directly. There is no web view.

On the Board, tap **Needs you**, **Working**, **Waiting** or **Idle** to
show just those sessions. **All** brings back every group, including pins
and projects. A `+` means the count can grow as more sessions load.
Search works across sessions regardless of the filter.

Tap the hub name to see it in full. A long name shortens in the middle to
fit one line. The time below it tells you when the saved Board last changed.
If the hub stops answering, the Board shows **Reconnecting** here or above
your search results. As you scroll, a symbol in the navigation bar takes its place.

Use **Live order** beside the hub name to put newly created sessions or
recent activity first. The phone remembers this choice and uses it for
**Needs you** too. Project lists have a separate order setting.

The conversation title stays small in the navigation bar while you scroll
or use Find. The session state or a delegate's parent conversation appears
below the title. Tap a delegate's name to see its full identity. Look for
the project at the top of the **Session details** menu.
In landscape, while the on-screen keyboard is up for a message or an answer,
the toolbar and the heading step aside. A question's composer opens upward
over its field, as the message composer does.
On a Duo the side toolbar stays. Nothing steps aside during Find, with a
hardware keyboard, or at the accessibility text sizes.
At the bottom of the thread, current activity appears just below the title.
It uses the Board's description unless the conversation has moved on to
a new step or retry. Tap a wait on agents to see who's running. Scroll back
and routine activity disappears. Warnings stay visible.

Your messages sit on a light tint. Their text lines up with replies and
the **Steps** disclosure. Pull the transcript left to see
when you sent a message, when the agent replied, or when an action started.
For earlier days, the date appears beside the time. In Find, the time moves from the start
of the reply to the selected passage, including an excerpt below a code
block. Let go to hide the times. Pauses and changes of day leave no
timestamps in the conversation. Scrolling a
wide photo strip, code block, table or diff sideways leaves the transcript
still. The agent's work between two things it says is one action group,
headed by its count at every level: closed at Chat and open at every other
level. Consecutive actions share a count even across turns. A message,
report, unread divider or other visible item separates groups. Hook
results and notes handed over count as actions; thoughts, nudges and
reminders sit among them uncounted. A group counts what it opens to at the
current level, so Chat, which hides hook context and handed-over notes,
does not count them; a hook that failed is shown and counted at every
level. The count line stays in its place from
the first action, carries that action's time, and says how many of its actions failed, open or folded,
with the failed mark ahead of its words, or the working ring while any of
its work runs. At Tools, Activity, Full and Custom each later action keeps
its own time. In an expanded Chat or Intent group, pulling sideways also
shows the time of the first action in each later turn.
A running call carries the ring in place of its glyph.

What you open or close in the recorded transcript stays that way, kept
with your reading place for each conversation through leaving it, new work
arriving, older history loading, reconnecting and a relaunch. A warning the
conversation could not place in a turn keeps what you set only while the
app keeps that conversation's thread. Closing a group keeps what you opened
inside it, a reminder that folds opens and closes apart from the
notifications delivered with it, and a preview you grew with Show more stays grown.

The phone shows its own level if you picked one, else a mobile default it
saved that has not reached the hub yet, else the hub's mobile default. While
it follows the mobile default, a new one from the hub, saved on another
device or read as the phone connects, shows at once and keeps what you
opened. A change in this phone's Settings that changes the level it shows
(picking a level, following the mobile default again, saving, editing or
discarding a mobile default) sets every row of every conversation to that
level's defaults: at once in the one you read, and in the others by the
time they are next shown. Nothing else does. Find opens what matches and shows
rows the level hides without counting them. Such a row changes no group:
inside an open group it is listed among its members, and otherwise it
stands on its own. Find puts everything back when it closes.

**Needs you** floats over the content on the waiting or refused pill's
line, above the composer: tapping opens the next session that needs you,
holding lists every session that does, and it is gone when nothing does or
while this conversation's own question or approval is up. The pill and the rest of the
dock's first row stop short of it, and it stays in reach with the keyboard
up. When Duo uses its vertical rail, the button lives there with the
conversation's other toolbar actions, level with Send when the two sit
side by side. Idle sessions and **New session**
are the Board's own, and back to it is the system chevron or an edge
swipe. Find hides the floating button and secondary toolbar actions while
you search. Switching keeps each session's draft and reading
position. In a wide layout, opening a hub restores the most recently opened
session when it is still available. Otherwise the detail column asks you to
choose from the Board. The Board stays
available, and unread replies are not opened or marked read automatically.

Once **Needs you** finishes loading, **Skip for now** opens the next
waiting session without answering the current question or granting or
denying permission. You can open any visible Board row while you wait.
Come back while the hub is open to finish your answer. The phone keeps your choice,
note and custom text for that question, including text set aside while you
try another option.

Open a waiting question from the Board to see its formatted prompt, answer
choices and any reason or fallback the agent provided. An answer field for
your own words follows the choices, and once you choose an option a field for an
optional note follows it. The answer field and Send sit in the composer capsule,
and Next question and Skip for now sit under it. All of it scrolls with the
question in the transcript. The message
composer stays hidden while the question loads and until the last question
clears, then returns with your draft. While a question or approval is pending,
you can still select text and remove queued messages. **Quote in reply** and
**Edit** become available again when the draft can open. One line above the
waiting messages says when **Edit** is off.
The card uses the choices recorded when the tool ran, including
edits from a pre-tool hook. When an outline omits that result, the app fetches
the call and presents the complete set in transcript order. A later turn can ask
another question using the same provider call ID.
Open the recorded question in the transcript to reread its prompt and choices.

A Markdown file's preview draws its mermaid diagrams, as a reply does. Each is
drawn when it comes near the screen, including one inside a long quote or list
item.

**Settings → Appearance** controls the Board, conversations, session details,
hub settings and editors on this iPhone. Choose System, Light or Dark. Text
size follows iPhone Dynamic Type by default. Adjust it for Evener, or size
code separately for commands, files, diffs and logs. Smallest and Very small
are available for both, with Smallest text also sizing native controls.
Accessibility text sizes remain the minimum, up to iOS accessibility size 3,
the largest the app draws text or code at (`ReadingPreferences.largestSize`).
Compact and Comfortable spacing
change how much room reading and browsing use. These appearance choices stay
on the phone across launches and hub changes. **Settings → Transcript
verbosity** changes this iPhone’s override immediately and edits the hub's
mobile and desktop defaults, including custom reasoning, tool and diagnostic
visibility. Settings and Session details use Close to dismiss the sheet.
Chat keeps user and assistant messages and authored
steering visible. Chat hides timing, token count and cost rows while keeping
those preferences for other presets. What is said to you, what needs you and
what failed show at every level, Chat included: a failed turn, warnings and
errors, a hook that failed, the agent's quiet notes, and pending approvals
and their recorded decisions.
**Settings → Keyboard shortcuts** edits the paired hub's
shared bindings and the hardware keyboard's Return behavior on this phone.
With the default bindings, press **⌘K** to switch sessions, browse the current
workspace's files or open a command. **⌘F** searches the active transcript.
When Return sends the draft, **Shift-Return** inserts a line break at the caret.
In New session, **Return** inserts a line break and **⌘Return** starts the session when Start is enabled.
**Settings → Notifications** has one switch for each thing Evener tells you
about: a session that needs you (a question, an approval, an awaited reply, a
warning or a restart; on by default), a session whose turn fails (on), and a
working session that stops with a reply you have not read (off). While the
app is open, a banner tells you; otherwise a notification does. A
notification arrives only while iOS lets Evener run. After the app has been
closed, that is when iOS next gives Evener a background refresh: Evener asks
for one at most every fifteen minutes, and iOS decides when, and whether, it
runs, from how often you use the app, the battery and the network. Each
refresh reads every paired hub, posts what changed and closes the connection
again. With Background App Refresh off for Evener, or in Low Power Mode, none
runs, notifications come only while Evener is open, and the settings say so.
The same cause notifies once, even across a relaunch, and its notification goes away when the cause ends: the request is
answered or decided, the turn is retried, the session works again or is
archived, or, for a stop, you read the reply. Tapping a notification opens
the session on its hub; an approval opens at the decision. The app's icon
counts the sessions that need you. Evener asks for permission only when you
turn a notification on, or once from the Board's Needs-you section the first
time a session needs you; after a refusal, the settings say so and link to
iOS Settings. The same page holds the banner's haptics and whether banners
wait while you read a document or edit a message.

Opening a conversation saves the recorded messages and tool results you loaded,
including earlier pages you read. Recently opened conversations across all hubs
share 100 MB on this iPhone. When the hub is unreachable, open conversations
from their usual Board rows and keep writing a draft. Under **All**, **Recent**
also lists saved conversations missing from the last Board until the next
one arrives. Evener resubscribes with the saved snapshot identity on reconnect.
An unchanged transcript needs no message bodies. On a hub with outline support,
the phone reads the outline first. Scrolling, opening evidence and searching
fetch the bodies those actions need. Unchanged items keep their existing files
on the phone when a new message arrives. If the hub replaces the history or
can no longer supply the intervening changes, the phone reads a fresh window.
An older saved response cannot restore messages that a more recent page omitted.
Under **Settings → Storage**, **Clear downloaded history** removes saved
transcripts across paired hubs. The conversation you have open stays readable.
Drafts and pending messages stay on the phone. Reopening a conversation online
downloads its history again.

On a paired hub, **Session info → Share web link** opens the system
share sheet with the conversation's web address. **Saved links** holds URLs
the session collected, such as pull requests and documentation.

Tap a tool step to read its request and result. Commands, file contents and
diffs wrap within the reading column. Shell commands appear in full with Bash
syntax coloring above their terminal output.
Structured results show fields, lists, messages and attachments above the
recorded arguments. Copy retains the original recorded inputs and output.
Tap an agent in a tool result or a report preview to open that child's transcript
on the host that ran it. Report previews render the opening Markdown blocks. A recorded
job list shows its first three agents inline. Open its details to browse the rest
and return with Back. If a report names only a delegate ID, Evener looks for its
transcript in the source session’s agent roster, including older pages. When the
hub cannot identify one child, the roster shows which ID couldn’t be opened.

Markdown can link directly to the work a message describes. A job link opens
its log under the session that owns the job. A task link such as
`[release checklist](task:3)` opens that task in the source session.
An agent link opens the known child or the source session’s agent roster.
A session link opens its conversation. Bare canonical job, delegate and watch
IDs are also tappable. File references resolve against the source session’s
working directory, artifacts or scratch directory and open in the file reader.

An approval row on the Board opens the pending decision in its conversation.
Pending sandbox requests appear in the transcript with the operation, target,
scope and decision buttons together. The composer and keyboard give way while
a request is pending, and so do Stop and **Needs you**: with no messages
waiting, the card is the last thing on screen. To stop the turn, Deny, then
Stop in the composer that returns (with an empty draft, as at any time while
the agent works). While the hub is out of reach, or the hub reports the
session's host away, Deny cannot reach the session, so Stop stays under the
card. Stop also
stays while you read with Find or in located history, and on a Duo folded
like a laptop, where the dock has the half below the fold to itself and the
conversation ends at the fold. Each request needs its own decision. After the last one clears, the composer
returns with its unsent draft.

Hold a Board row and choose **Session info** to inspect it without opening its
conversation. Close Info to return to the Board.
Use the menu beside **Projects** to switch to **Archived projects** or
group projects by host on a multi-host hub. Hold a project for its favorite,
archive and deletion actions. Expand a project to browse its archived sessions.
Board search finds sessions and active projects by name or project directory.
Hold a session row to preview its notes and task progress. Manager sessions carry
a marker on the Board. Project session lists can be ordered by recent activity.
An exact project name or directory appears above the matching sessions.
Closing search returns to the project catalog and expanded projects you were browsing.

Hold a passage in an assistant reply and choose **Quote in reply** to append
it to your draft. In a multi-file patch, **Changed files** jumps to the chosen diff.

At the live end, tap the activity line under the title to open the current tool
or the delegates the agent is waiting for. Scroll back and the line hides.
Warnings stay visible.

Open the conversation’s sections menu to see the project name at the top.
Use the shortcuts to go straight to **Session info**,
Agents, Jobs, Watches, Tasks, Saved links or Notes. Choose **Session details**
to browse the directory, including Files. In a read-only subagent transcript the menu
belongs to that agent: **Tasks** opens its checklist and **Agents** opens its
children. Open a delegate or job from a list and Back returns to that list.
Closing session details returns to the passage and draft you left.

**Jobs** lists this session's background commands. Search by job ID,
description, or command. Tap **More jobs** outside search to load
another page. Tap a job to read its log. Scroll back for earlier
output and tap **Jump to the end** to follow the tail again. The
**Copy** menu can copy the command or the loaded output. A gap in
the log means the copy may be incomplete.

In **Notes**, leaving the field schedules a save after ten seconds. If the hub
connection drops during a save, the iPhone keeps your note and retries when
the same session can take notes again. Reconnecting leaves active typing alone.

In **Session info**, tap the name or goal to edit it in place. Choose a model
from the host’s catalog, a reasoning effort or default, or a Board pin section.
**Session actions** offers commands the session supports, including forking,
compaction, clearing context and shutdown. Archive is available from an
eligible stopped session’s own conversation. In the composer, `/model`,
`/effort` and `/goal` open their editors or accept a value directly. When the
message field is focused or holds a draft, the draft takes the full capsule
width and the bottom row shows Attach, the context fullness ring, the session’s
model and reasoning effort as one quiet trailing-aligned cluster, and the
trailing action: tap the model to open the catalog, or the effort value to
choose a level.
Offline or read-only sessions show the values without controls. Reasoning
effort applies from the next model request; a model switch applies from the next turn and can resume a turn
waiting on quota. Touch and hold a sent message to fork at that point and edit
its original text in the child.

The model picker groups the host’s catalog by provider instance. Search by name,
model ID, or full `provider/model` identity. Recent entries use the current
catalog’s metadata. Each row shows the capabilities, context window, pricing,
and warnings the host reports. A provider notice leaves the rest of the catalog
available. New session, Session info, the model command, and launch defaults
use the same picker.

Tap **+** at the leading end of the composer’s bottom row to attach a photo or
file or paste from the clipboard. Typing `@` completes `@file` references, and
typing `/` offers the target’s skills and plugin commands. Selected skills and commands stay in the
draft as removable items.

In **New session**, write the first message and add photos or files. Choose
the project and, if needed, the host. Choosing a model returns to the draft.
If the model offers reasoning levels, change **Effort** directly on the form.
Use **Options** to choose a harness or enable plugins. Under **Options → Agent**,
set **Manager** to **Off** (the default), **All projects** or **This project only**.
**Start** waits for pending picks and sends them in selection order.
Inspect a launch plugin to see the components and diagnostics the host reports.
Under **Options → Advanced options**, edit settings for this session
and preview the configuration the host will apply. The saved new-session
draft keeps these choices. Project and hub defaults are edited in Settings.

When the hub and selected remote host support retrying a launch, Start saves
a key with the draft. If the reply is lost, retrying the unchanged draft uses
that key to recover the original session. After reconnecting, the phone waits
for the hub to confirm the host’s support before retrying.

In Files, Photos or Safari, choose **Share → Evener**. Open Evener to add the
saved items to a new session or an existing conversation. A fresh launch draft
opens on the hub’s remembered setup, or its most recent project. An existing
draft keeps its choices, text and attachments. Choose **Later** to keep the items
in **Shared items** on the Board. You decide when to send the draft.

Choose **… → Browse files** in a conversation, or tap the working directory
under **Session info**. Tap a folder to browse it, tap the eye to
include hidden files, or search by filename or path across the workspace.
Matches show their enclosing folder. Search returns up to 50 ranked entries.
Folder listings and file reads come from the session’s host and need a
connection. The phone does not download the working directory for offline use.

Tap a file to read its current contents. The same reader opens paths in
replies, delivered attachments and recorded tool calls. Text and Markdown links
appear immediately. File paths become tappable as the reply streams, without
moving the text. Markdown can switch between rendered text and source.
Tap an image to zoom. **Share file** and
**Save file** export the full file even when its preview is truncated. An
unfolded Duo can keep the file beside its source. Back on a narrow screen
returns to the folder, search results or message you opened it from.

Hyphens and quotes stay as you type them in every field: the iPhone's smart
punctuation is off in Evener, so a command or a flag is sent and found as
typed.

Open **Find** (⌘F with a keyboard) and type to search downloaded text. Find
opens matching tool calls whose results are already on the phone. Tap a call
to fold it without losing the match. Open a call to load a missing result.
Tap the result count beside the query to
search the whole conversation, including older pages, thoughts and collapsed
tool output. Find distinguishes repeated occurrences and keeps the selected
passage in view when you close it. In a paragraph, a heading or a message you
sent, the match stays marked where it is until you read on. In a code block it
is marked where it is too; if the block cuts its line off or the line runs past
the side, the line stands under the block. Matches
inside a recorded agent receipt show the field and matching value. Offline,
Previous and Next cycle through downloaded matches. Find marks results as
partial when more history or item text remains on the hub. The open results
list searches the rest when the connection returns.
To quote part of a message, touch and hold it, choose **Select text…**, select
the passage, then tap **Quote in reply**. Evener appends it to that conversation’s
draft. For a full block, choose **Quote in reply** directly from the message menu.
Notes, link changes and compaction requests have native evidence views showing
the recorded text, additional arguments and diagnostics.

An expanded tool step is one inset block. Its first line names the call: the
kind, what it acted on, and for an edit that completed the lines added and
removed. Under it is a glance at what the call did. Code, diffs and machine
text are lines in the code style: changed lines for edits, submitted source
for writes, numbered lines for reads, output for commands, matches and
entries for searches. Each line is cut at the block's edge. It holds the first
320 characters of its line, which can be selected and copied; the full
details hold the whole line. VoiceOver reads a line's number before its
words. An added or removed line sits on a tint that runs the block's whole
width. A file or a diff shows its first six lines. A command's output shows
its last three, where its result is. Any other machine text shows its first
three. Prose, such as a fetched answer or a skill's instructions, shows a few
wrapped lines of rendered text. What a failed call said went wrong is in the
code style: shown whole up to six lines, and as its last three when it is
longer, with the whole of it in the full details. A failed call whose result
holds more than words is cut as a successful call's is, except that its words
keep their last lines by the same rule and the result's own top-level `error`,
`stderr` and `message` fields come first, in that order. A watch call shows its
watches. The block's last
row, **Full details**, opens the complete recorded evidence, and says how many
lines the glance left out, how a command ended and how long it ran, or that
the call failed. At accessibility text sizes the call's kind, target and
counts each take a line of their own. At the Tools level a folded step shows
the call's first line as a row under its intent. A patch that changes several
files, or adds, deletes or moves one, names each file by its path on a line
of its own, which counts among the six. An edit shows the old and new text
under the file named in the call, even when a line looks like a patch header.
Counts cover only that text. An empty replacement adds no lines; a blank line
counts once.
If both sides contain text and only one ends in a newline, the full diff marks
the line missing the newline. A linked file path opens the current working file.

In New Session or a conversation, choose a catalog skill or command to
insert it as an inline pill. Its slash reference stays in the draft text and
travels with the structured selection when sent. Backspace removes the pill
in one step. Staging an attachment inserts a matching pill at the caret.
Deleting its marker leaves the attachment staged, while removing its tile
removes its marked reference. File mentions retain their editable text. The
completion list scrolls vertically. Choosing a built-in session action such as
`/goal` inserts its invocation so you can edit the argument before sending.

In **Chat**, tap the action count between messages to see what the agent did.
**Intent** opens the group and shows each action in italic, with the agent's
thoughts between them where it thought between calls. The group's lines
share its count's edge. A thin line joins the marks ahead of their words and
ends at the last one, so you can see where the group ends, and they read
a size under the agent's replies. A lone call stands
under its count line too. Tap an intent to inspect just that call without leaving the
conversation. **Tools** adds each call’s command or target. **Activity** also
opens its recorded results. **Full** includes recorded thinking. A failed
ordinary call stays in the group as one row, with a red diamond where the
mark of its kind would be.
Open the details button on an expanded call to read its complete evidence.
A folded thought shows one line of its words and a rough count of its tokens,
estimated from its length; tap it to read the rest, and the line keeps
only the word Thought and the count. At accessibility text sizes the folded
line of a thought that has preview words is those words alone, and the
count waits for the opened line; a thought with no preview words keeps the
word Thought and its count. The preview words are the hub's preview when it
sends one, else the last line of the thought that has words, read as plain
text. A thought still being written has no words of its own to show unless
recorded thinking is on, as in **Full**; there it shows its opening words.

What the agent did, and what the system notes about it, is a row at least a
tap target tall. Rows share one edge for their words, a step in from the
replies, and the column ahead of the words holds one mark: the kind of call,
or a status mark. A row that opens or goes somewhere is one line while it is
folded, cut at its end; opening it shows all of its words, and at
accessibility text sizes a folded row's words, a thought's preview words
among them, wrap to three lines before they are cut. A
notice with nothing to open shows all of its words. A row whose job, watch or
agent the app cannot reach keeps a two-line name, and under it an agent's
whole report or the system's whole words.

A notice is a row of its own words, however long: a short one is a plain
row, and a long one folds to its first words and opens in its own line.
What a notice opens to is set as a row's words, under its line. What says
something failed is red with the red diamond in the column: an error, a
hook that failed (which opens to the hook's summary and exit status, as
code), and a
failed turn. A warning, where nothing has failed yet, placed in a turn or
not, is a row with an amber warning triangle in the column and its words in
amber; its line opens to the rest of what it says and what to do about it.
Notes handed over open in the agent's face. A failed turn that Retry can
still act on is a card on the replies' edge, as the Board shows it, with
Retry while retrying would do something (at Chat, only while the
composer is on screen: Find, located history, and the conversation's own
question or approval hide Retry with it); an older failed turn is a row
among the rows around it that opens to what failed. A failed turn states
its error once: an error notice that says the same thing is left out, and
an earlier, different error stays. When the agent ends a turn quietly, its
note is said as a reply is, on the replies' edge, in lighter ink, and its
commentary is set as a reply's Markdown in the same ink. Diagnostics can
show a turn's duration, token count and cost under it. Pull left to see
when a message arrived.

What the agent thought or did unfolds in place, with a chevron after its
words. What lives elsewhere, a job, a watch or an agent, is a row with a
chevron at its trailing edge that goes there in one tap. When one of them
reports back, its row says what happened and names it: an agent's report
shows up to three lines of its words and opens its transcript, a job shows
its last line of output and opens its log, and a watch, named by its note,
shows the line that matched and opens its details, where its rule and the
job it watches are. A failure keeps its red mark, and a report with concerns
its amber one and the concerns. A reminder from the system that goes
nowhere, like the one about quiet jobs, folds like any notice.

A recorded job list preserves the order and status returned by the tool, and
shows a short preview of the filter it was called with. A short preview of
structured arguments or a structured result lists at most three entries of the
outermost list or object. Inside that, a list with no object or list in it shows
its first three, and any other list or object shows one. Deeper ones show only
their count. A result in several parts previews the first two. Where a short
preview leaves items, fields or results out, a line at the end of that list,
object or result says how many. Identifier fields left out beside other fields
are not counted, and an item shown as its title and status has no such line. The
result of a message to an agent is not shortened this way, and a watch call
shows its watches. The whole call is on its Full details page.
Tap a shell job to read its log or an agent to read its transcript. Watch
previews show the recorded condition and note.

Starting an agent and sending one a message are each one row that names the
agent, or says only "an agent" when neither the call nor the Agents list, as far
as it is loaded, has a name for it. Tap it to open the
agent's conversation. A message's row shows up to three lines of what was
said. Touch and hold the row for **Full details**: the prompt or the whole
message, and what the call returned. Until Evener knows which agent a call reached,
and when the call failed, the row opens in place like any other step. It also
does while Find matches its words. Expand a whiteboard update to read the
saved note, with **Now** and **Next** on separate lines.

Tap a task to read its dependencies, prompt and progress notes, or a watch
to see its recipient, schedule and recent deliveries. A live delegate opens
its own conversation and draft. **Technical details** in Session info includes
token usage, estimated cost and the access settings the hub reports. Under **Settings → Manage hub →
Plugins**, browse the selected host's marketplaces and manage its installed
plugins.

**Settings → Hubs** lists the hubs paired with this iPhone. Select one to
switch hubs, or use Add to pair another. Conversation drafts, new session
drafts and their staged attachments belong to this pairing. Choose **Keep hub**
to return and finish or copy them before removal. When removing a hub with
pending or recoverable submissions, choose whether to keep the pairing or discard the
local submissions and their attachments. Removing a pairing cannot cancel a
message the hub has already received. Under **Current hub**, **Manage hub**
opens provider connections, credentials,
remote hosts, MCP servers, AGENTS.md and launch defaults. Choose the
machine before editing its settings. The hub supplies the editable launch
options. The paired hub supports model overrides and MCP discovery. When
configuring a remote host through that hub, you can inspect its advertised
models and edit its MCP configuration.
For launch paths, MCP configuration files and project overrides, **Browse**
lists folders on the machine you selected. You can also type a path.

Under **Manage hub**:

- **Hub updates** shows what is running and what to do next. **Restart to apply**
  uses the build already on disk. If the channel offers a different build,
  expand its review to replace the installed build instead. **Build details**
  shows the revisions, dates and installation path the hub reports.
- **Hub details** shows the controller’s build and agent definitions. Expand
  **Build and storage details** for the storage locations and session index.
- **Manage hosts and updates → Update hubs** lists managed machines. Choose
  one host, review the target and restart behavior, then confirm deployment
  to that host. Return to the list to check progress or choose another host.
  Use **Manage** to add a host, edit its connection or provision configuration.
- **Resident daemons** lists running session processes and shows their
  retirement eligibility and process identity.

**Settings → Pair another client** creates an invitation. Scan its QR code on
the receiver or play the setup sound, compare all four lines, and approve the
matching device. The direct sign-in link in that screen grants immediate access.
Session details shows the repository when supplied. Recognized GitHub,
GitLab and Bitbucket repositories open from that row.
On a controller with provisioning support, open a remote host to inspect its
plan, select resources, apply them and return to the saved operation report.

The phone rereads AGENTS.md or the current launch layer before saving. A
launch field edit preserves the other fields in that read. The hub accepts
whole-document and whole-layer writes, so two clients saving at the same
instant can still overwrite one another.

## Change a waiting message

Look above the message box for a waiting card. If it has several
actions, tap **More** to see them all. If the dock has no room,
look in the transcript.
A message on its way appears there too. The phone shows at most
three queued messages across both places and counts the rest.
The queue can include messages from other devices and Manager sessions.
Tap **Manager** above a message to open the session that sent it.
The same link works after delivery.

- To bring one queued message forward, choose **Steer now** while
  the agent works or **Send now** when it rests. Where offered,
  **Steer with all queued messages** or **Send all queued messages
  now** includes the messages you see only as a count. Use it only
  if you want to send them all. It leaves your draft alone. Sending
  work after Stop can release other waiting messages.
- To change queued text, choose **Edit**. The phone adds the text
  after your draft and keeps the skill and command selections,
  including valid inline mentions. Then it asks the hub to take the
  message out of the queue. If the phone warns that the
  message may still be queued, check the queue and transcript
  before sending. The original may still run.
- **Remove** asks the session to take one message out of its queue.
  Queue actions need a connection and a session that can accept them.
  A shut-down session shows its queue without those controls.
- A waiting card can list attachments by name or type and show
  available file sizes. A held or refused card may show only text
  or an attachment count. A pending message appears on a card or
  in the transcript. Only the transcript shows available photo
  previews. **Steer now** keeps available previews. A message with attachments or
  incomplete input may offer steering and removal without Edit.
  If the hub refuses a promotion, the phone can restore a complete
  saved text and selection copy. A preview alone stays available
  for review.
- For a message that hasn't left the phone, look for **Discard** on
  its waiting card. It may be the only button. If the message appears
  in the transcript, touch and hold it there. If Stop held it, use
  **Send now** or **Discard** on its card. A held request to send
  the whole queue loses **Send now** if the queue changes.
- If the phone cannot confirm delivery, check the conversation before
  repeating the request. Discarding a local copy cannot recall it.
  If the hub cannot read the conversation, you can edit a restorable
  waiting message. **Send** can retry a message restored by itself
  and left unchanged under the original ID. Changing its text, adding
  it to another draft, or choosing **Steer** creates a new request.
- When restoring an older message, check every image and file
  reference before sending. The phone can renumber text such as
  `[image 2]` even if you meant it literally.

A correction the session has accepted for a later turn stays in the
transcript until it can run. It says it delivers with the next turn.

**Send and resume** saves the message on the phone before reconnecting to
the hub. If the daemon returns a replacement session, the conversation and
the draft follow it. A Stop received while resuming holds the pending input.

## Build and run

Use Xcode 27.2 to match CI and install
[XcodeGen](https://github.com/yonaskolb/XcodeGen) (`brew install xcodegen`).
The app runs on iOS 27.1 or later.

From the repository root:

```sh
ios/scripts/build-app.sh --launch
```

That generates `ios/Evener.xcodeproj` from `ios/project.yml`, builds the app,
and launches it in the `Evener Native Pro` simulator. Pass `--simulator` to
choose another. Run `ios/scripts/build-app.sh --help` for the rest.

To open the project in Xcode, generate it first:

```sh
xcodegen generate --spec ios/project.yml
```

## Run on a phone

Create `ios/Config/Local.xcconfig` with your team:

```
DEVELOPMENT_TEAM = ABCDE12345
```

The app and share extension use the same App Group to deliver files after
the system share sheet closes. Use `group.com.primeradiant.evener.ios` for
Debug profiles and `group.com.primeradiant.evener.native` for Release profiles.

Then build for the device by its identifier (`xcrun devicectl list devices`):

```sh
ios/scripts/build-app.sh --device 00008160-000000000000000A --launch
```

## Test

```sh
ios/scripts/test-kit.sh
```

This runs the `EvenerKit` unit tests on the Mac. The views in `EvenerUI` are
checked by running the app, by eye and with the UI tests below. View logic
that can be tested without drawing is tested in `EvenerViewTests`. The package
is iOS only, so the app's `Evener` scheme carries those tests and this runs
them through it in a simulator, as Swift CI does:

```sh
ios/scripts/test-views.sh
ios/scripts/test-views.sh --only LivenessWordsTests
```

Tests that need a hub are skipped unless they are given one. This builds a
disposable hub from the checkout, with a HOME of its own under
`ios/build/hub/`, runs those tests against it, stops it, and checks that
nothing of it is left running:

```sh
ios/scripts/test-live.sh
```

Swift CI runs the same command against the Go hub from the same checkout,
using the repository's pinned Go toolchain. One test makes the hub ask GitHub
for the newest release, so it is skipped unless `EVENER_UPDATE_CHECK_E2E=1`
is set as well.

[Building and distributing](../docs/design/mobile/ios-build-distribution.md)
says what each lane of Swift CI proves and which changes run it. When a test
starts reading a file it did not read before, list the file in
`ios/ci-lanes.json`.

## Run it on the demo hub

A debug build opens on any screen without pairing and without tapping there.
The demo hub lives inside the app and speaks the real protocol, so every
store behind the screen is the real one.

```sh
ios/scripts/build-app.sh --launch -- -demo
ios/scripts/build-app.sh --launch -- -demo -session question
ios/scripts/build-app.sh --launch -- -demo manager-messages -session local:worker
ios/scripts/capture-screen.sh --out ios/build/screenshots/overview.png -- -demo -session working -sheet overview
```

| Argument | What it does |
|---|---|
| `-demo [scenario]` | Runs on the demo hub. The scenario is `standard` (the default), `busy`, `idle`, `empty`, `steady-bands` (`standard` with the working session's turn held open and the streaming exports session at rest, so the Board's bands never change: one session in Working, one in Waiting, and the Needs you deck above them), `partial-delete` (an ended parent with two ended children whose tree delete removes one child and skips the other child and the parent), or `transcript-rows`, which is `idle` plus two sessions. The first, opened by `-session transcript-rows`, has a transcript with a failed call inside an action group, a failed hook, notices in a run, a watch with a long note, a job's ending that starts a turn of its own, a quiet note with commentary, a notice too long for one line beside a short one, an error in a turn that went on, and a warning. The second, about receivers' retry notes (`-session local:c3cb333efb11588bdc2fd9`), has one action group of 24 calls, 20 of them failed. In `idle` and the scenarios built on it, the conversation about fixing links after a docs move (`-session local:03d57ca6c08a971992a95c`) holds a failed link check whose report runs longer than an opened call's preview shows, and the conversation about launch time on older devices (`-session local:56cebc86a2563f2e8ba968`) holds a job's ending and a reminder about quiet jobs delivered together. The conversation about upgrading the date library (`-session local:5f9c70283b5e34b98e44ea`) starts an agent without naming it and messages it. |
| `-session <which>` | Opens a session's conversation. `<which>` is a session ref, or one of the demo's named sessions: `working` (a goal, tasks, two delegates, a running job), `waiting` (a turn that ended while its two delegates run), `question`, `approval`, `failed` (an older failed turn above the one Retry acts on), `long` (a transcript that holds everything a transcript can), `ended` (a stopped top-level session), `diagram` (a reply with a mermaid flowchart that draws), or `brokenDiagram` (a reply with mermaid that does not parse, shown as source). |
| `-sheet <name>` | Presents `new-session`, `overview`, `settings` or `add-hub`. `overview` is of the session `-session` names, else the demo's `working` one. |
| `-push <what>` | Pushes inside the open conversation its first `delegate` transcript, its first `job` log, or the `evidence` of its first tool call. `evidence:<tool>` picks the first call of that tool (`evidence:shell`, `evidence:apply_patch`), and `evidence:failed` the first call that failed or exited non-zero. `session:<which>` pushes that session's own transcript, as following a link to it does, taking what `-session` takes. Without `-session` the demo's `working` session is opened. |
| `-alert` | Retries the demo's failed session. A few seconds later it asks for an approval, which raises the alert banner unless that session is the one on screen. |
| `-fresh` | Runs as a fresh install that keeps nothing: no saved hubs, and nothing read from or written to the Keychain, user defaults or disk. Without `-demo` this is first run. |
| `-lateReads <seconds>` | Runs fresh, and the demo hub answers each conversation read that arrives in its first `<seconds>` only once they have passed, as a slow hub would. `DockTests/testAMessageSentBeforeTheConversationIsReadShowsAtOnceAndIsSentOnce` sends in that time. |
| `-reach <state>` | Runs, fresh, with one saved hub the app cannot talk to. `unreachable` never answers (the one quiet line), `lost` answers the first connection and drops it when the first conversation is left (that conversation is saved on the phone, and the hub is gone for good), `refused` refuses the credential, `app-update` is a hub one protocol version ahead of the app, `hub-update` one behind. |
| `-notifications <permission>` | Runs as if iOS said `undetermined`, `allowed` or `denied` about notifications, without asking iOS and without showing any; asking, when undetermined, is answered allowed. Without it the app uses iOS's own notifications: on `-demo busy`, sessions stop within a minute or two, one turn fails and one ends on a question, which raise notifications while the app is under Control Center or in the switcher. `NotificationTests` receives one and opens it. |
| `-backgroundRefresh [seconds]` | Each time the app goes to the background, waits `<seconds>` (5 when none is given), holding the app awake for the roughly 30 seconds iOS allows (keep the wait short: the run itself may take 20), and then runs the background refresh iOS would run: every paired hub, or the demo, is read, what changed is posted, and the connection closes. The simulator never runs a real background refresh task. With `-demo`, retry the failed session before going to the background, and its approval arrives as a notification. |
| `-transcriptMeasure YES` | A transcript measures its own scrolling: for twelve seconds after each message sent it records when every frame is delivered, then says how they went over the top of the transcript (`transcript.measure`) and on standard output. `TranscriptTests/testScrollingWhileAReplyStreamsIsMeasured` flicks the transcript meanwhile. |

The arguments combine, and `-screen` (below) still stands in for the whole
app when it is given.

## Drive it with UI tests

The UI tests in `ios/UITests` launch the app with the arguments above, find
elements by accessibility identifier, wait for them without sleeping, and
save screenshots to the Mac:

```sh
ios/scripts/ui-test.sh
ios/scripts/ui-test.sh --only ShellTests/testEverySheetOpensAndCloses
ios/scripts/ui-test.sh --simulator "Evener Native Duo" --shots ios/build/screenshots/ui
```

`ui-test.sh` runs any test target of the `Evener` scheme: `--target` names
it, and `--only` names a class or test inside it. Without either it runs them
all: the UI tests, the share extension's tests and the views' unit tests.
`test-views.sh` is `ui-test.sh --target EvenerViewTests`.

A test is a subclass of `EvenerUITestCase`:

```swift
final class OverviewTests: EvenerUITestCase {
    func testAJobOpensItsLog() {
        launch("-demo", "-session", "working", "-sheet", "overview")
        tap("overview.directory.jobs")
        tap("overview.job")
        waitFor("jobLog.output")
        shot("overview-job-log")
    }
}
```

`launch` always adds `-fresh`, so nothing an earlier run left on the
simulator changes what a test sees. `waitFor`, `tap`, `type(_:into:)`,
`first(_:in:)` and `waitUntilGone` take identifiers; `shot(_:)` saves
`<name>.png` under the `--shots` directory.

Tests never look for an element by what it says. Every element a test needs
carries an identifier: a dotted path, area first, in lower camel case.

| Identifier | Element |
|---|---|
| `board`, `board.title`, `board.updated`, `board.settings`, `board.newSession` | The Board, its heading, update time, and toolbar buttons |
| `board.section.needsYou`, `.working`, `.waiting`, `.recent`, `.conversations` | Board sections, with `.recent` identifying Idle and `.conversations` identifying saved rows outside the last Board |
| `board.section.<name>.header` | A section's header |
| `board.row.<ref>` | A session's row; `first("board.row.", in:)` finds one in a section |
| `board.filter.all`, `.needsYou`, `.working`, `.waiting`, `.idle`, `.empty` | Session filters with counts, and the empty result for a loaded Live group |
| `board.liveOrder` | Sort Live sessions and the Needs you queue |
| `board.section.projects`, `board.section.pin.<id>`, `board.project.<key>` | Projects, a pinned section, and a project's row |
| `board.projectLaunch.<key>`, `board.project.archive`, `board.archive.bucket`, `board.archive.row.<ref>`, `board.archive.more` | Project launch and inline archive controls |
| `board.card.<ref>`, `board.card.retry` | A failed session's Needs-you card and its Retry action; `board.deck.empty` is the line when nothing needs you |
| `board.needsYou.question`, `.approval`, `.warning`, `.restartNeeded` | A Needs-you entry drawn as a row, holding its `board.row.<ref>` |
| `board.notificationOffer`, `.allow`, `.dismiss` | The one-time offer to turn notifications on, a card above Needs you |
| `board.rowAction.archive`, `board.rowAction.markRead` | A row's swipe and context-menu actions |
| `board.search.results`, `board.search.row.<ref>`, `board.search.note` | Search results |
| `board.invitation`, `board.invitation.newSession`, `board.note` | An empty hub's invitation; the line when the first read cannot land |
| `board.hubMenu.add`, `board.hubMenu.leaveDemo` | The hub menu |
| `transcript` | The transcript, as a container |
| `message.manager.<ref>` | Opens the Manager session that sent a waiting or recorded message |
| `markdown.diagram`, `markdown.diagram.picture`, `markdown.diagram.toggle`, `markdown.diagram.fullScreen`, `markdown.diagram.close` | A drawn mermaid diagram, its picture, the control that flips it to source, and the full-screen view with its close button |
| `transcript.menu.quote` | Appends a quoted passage to the conversation draft |
| `transcript.menu.details` | The menu item on the row of a call that started or messaged an agent; opens the call's evidence page |
| `transcript.row.user`, `.assistant`, `.thought`, `.notice`, `.note`, `.quietNote`, `.warning`, `.error`, `.failure`, `.failedTurn`, `.time` | A row of the transcript by kind; a reply is one `.assistant` element for each paragraph, list item or block; `.failure` is the card of the failed turn Retry can act on, `.failedTurn` the row of an older one |
| `transcript.row.notice.failedHook` | A notice that a hook failed, a counted failure of its stretch |
| `transcript.mark.failed`, `transcript.mark.needsYou` | The status mark in the column of an error, a failed hook or an older failed turn, and of a warning |
| `transcript.actionGroup`, `transcript.call.<tool>.<key>`, `transcript.step`, `transcript.step.input`, `transcript.step.evidence` | The action count, a call and its controls, the intent disclosure, the call's own line and the row to complete evidence |
| `transcript.actionGroup.failed`, `transcript.actionGroup.working` | The mark on an action count's line: some of its actions failed, or its work still runs |
| `transcript.timestamp`, `markdown.codeLines` | A row's time during a left pull and the horizontally scrollable lines of a code block |
| `transcript.opened` | The text a thought, a notice, a warning, an error or an older failed turn opens to under its line; a thought's is set as Markdown and holds one element for each paragraph, list item or block. A long notice opens in its own line and has none |
| `transcript.step.file.<name>`, `transcript.toolChanges`, `transcript.writeSource`, `transcript.toolOutput`, `transcript.preview.line` | The current working file link, changed lines, submitted source and other results in expanded tool steps, and one line of such a glance |
| `transcript.notification`, `transcript.image`, `transcript.seen`, `transcript.retry` | What a delegate, job or watch delivered, as a container; an image; the seen divider; Retry on the card of a failed turn, at every level |
| `transcript.notifications` | The container of the notifications one steer delivered together |
| `transcript.go.job`, `transcript.go.watch`, `transcript.go.agent`, each with `.<id>` where the place holds several | A row that goes to a job's log, a watch's details or an agent's transcript: a notification's row (no id), the row of a call that started or messaged an agent (with the agent id), or a row inside a tool call (with the job, watch or agent id); `evidence.go.*` are the same rows on a call's evidence page |
| `transcript.watch.progress`, `.match` | A watch's progress update or output match, in place of `transcript.go.watch` |
| `transcript.watch.result`, `transcript.agents.more`, `evidence.agents.more` | A recorded watch that opens nothing; the button that shows the rest of a long recorded agent list |
| `overview.watch.go.job` | The job a watch watches, on the watch's details |
| `overview.watch.note` | The note a watch's notification carried, on the watch's details while the hub has no record of the watch |
| `overview.watch.notifies`, `.created`, `.ended` | A watch's facts on its details: whom it notifies (this session; absent if the receiver is any other), when it was created, why it ended |
| `transcript.saved` | The bar over a transcript drawn from its saved copy while the hub cannot confirm it (out of reach, or the check failed) |
| `transcript.pending`, `transcript.moreQueued` | A message on its way to the hub. Also a waiting one, and the count of queued ones not shown, while the dock has no room for its cards |
| `transcript.pending.discard` | Discard, on touch and hold of a message that has not gone out |
| `transcript.jumpToLatest`, `transcript.newBelow`, `transcript.jumpToApproval` | Return to the live end or jump directly to a pending approval from history; absent while a question's or approval's card is on screen |
| `transcript.loading`, `transcript.unavailable` | What stands in for a transcript that is slow to load, or cannot be |
| `imageViewer`, `imageViewer.done` | An image opened to the full screen |
| `conversation.overview`, `conversation.overview.details`, `conversation.section.<section>` | The session sections menu, its directory, and its direct section choices |
| `conversation.find` | Find in the transcript |
| `conversation.agentIdentity`, `conversation.identity.name`, `conversation.identity.parent`, `conversation.identity.close` | Child transcript title (alias with the parent as its value) and its identity sheet |
| `conversation.needsYou`, `conversation.needsYou.<ref>` | The floating triage button and the sessions its hold lists |
| `conversation.deferDecision` | Leave the question or permission pending and open the next waiting session |
| `conversation.heading`, `conversation.title`, `conversation.state` | Compact transcript header, session title and optional state |
| `conversation.project` | Project name above the shortcuts in the Session details menu |
| `board.rowAction.info`, `overview.info.actions`, `overview.info.action.<command>` | Session info from the Board and its command menu |
| `conversation.empty`, `conversation.landing.reply`, `.review`, `.resume`, `.newSession` | The unselected conversation column and its suggested action |
| `find.field`, `find.count`, `find.previous`, `find.next`, `find.done` | Find's bar |
| `conversation.dock.bar`, `conversation.dock.belowFold` | The dock's region: in its bar, or below a Duo's fold |
| `dock.field`, `dock.send`, `dock.stop`, `dock.steer`, `dock.notice` | The composer, its actions, and the line above it |
| `dock.context`, `dock.model`, `dock.effort` | The composer’s context indicator and model and reasoning-effort controls while it is focused or holds a draft |
| `dock.add`, `dock.add.photos`, `.camera`, `.files`, `.paste`; `dock.attachments`, `dock.attachment`, `dock.attachment.remove` | The "+" menu; the draft's attachment chips |
| `conversation.status` | Activity under the title at the live end, or a warning even when reading back |
| `dock.waiting`, `dock.waiting.row`, `dock.waiting.steerAll`, `dock.waiting.steerNow`, `.sendNow`, `.edit`, `.remove`, `.discard`, `.more`, `.editWaits` | Messages waiting to reach the agent, and their actions |
| `transcript.approval`, `transcript.approval.details`, `transcript.approval.allow`, `transcript.approval.deny` | The current sandbox request, its scope and its decision buttons |
| `dock.acp.permission`, `dock.acp.permission.option.<id>` | A harness permission choice the session waits on, and one button per offered option |
| `dock.harness.reconnect`, `dock.harness.resume` | The bar a saved harness resumes from, and its Resume button |
| `dock.harness.failure` | The explanation a failed harness generation leaves in place of the composer |
| `harness.diagnostic`, `harness.diagnostic.details` | Why a harness failed, and the disclosure holding the hub's full report: under New session's problem; in `dock.harness.reconnect`, the failed Resume's, else the thread's harness failure; in `dock.harness.failure`, the thread's harness failure |
| `dock.decisions` | The options for a harness permission choice |
| `dock.question`, `dock.question.text`, `dock.question.option.<n>`, `.note`, `.otherField`, `.previous`, `.next`, `.count`, `.continue`, `.send` | The question form in the transcript. Its answer field and Send sit in the composer capsule, with the conversation's `dock.add`, `dock.model` and `dock.effort` controls; Next question sits under the capsule |
| `sheet.overview`, `sheet.overview.done`, `overview.directory.<section>` | Session details and its category destinations |
| `overview.sections`, `overview.jump.<section>`, `overview.more.agents`, `.jobs`, `.watches` | Section navigation and additional activity pages |
| `overview.agent`, `overview.agent.stop`, `overview.agent.stop.confirm`, `overview.job`, `overview.watch`, `overview.task` | Overview rows; Stop on a running agent and its confirmation |
| `overview.note`, `overview.note.count`, `overview.note.link`, `overview.agentNote`, `overview.link`, `overview.link.remove` | Overview notes and links |
| `overview.info.name`, `.goal`, `.model`, `.effort`, `.pin`, `.context`, `.directory`, `.technical` | Session info controls and facts |
| `overview.copy` | Copy in the long-press menu of a fact, of the agent's note or, at accessibility sizes, of the line that names a file in a patch's preview |
| `overview.directory.files`, `files.folder.<name>`, `files.file.<name>`, `files.result.<path>`, `files.showHidden`, `files.more` | The inspected workspace, folders, recursive search and hidden files |
| `file.contents`, `file.save`, `file.share`, `file.closeBeside` | Current contents, full-file exports and closing the companion reader |
| `settings.launchField.browse`, `hostPath.parent`, `hostPath.entry.<name>`, `hostPath.useFolder` | Choosing a configuration path on its host |
| `settings.administration`, `settings.hubDetails`, `hubDetails.updates`, `settings.hubUpdates`, `settings.hosts` | Manage hub and its destinations |
| `hubUpdates.channel`, `.check`, `.details`, `.location`, `.current`, `.pending`, `.alternate`, `.install`, `.installAndRestart`, `.restart`, `.confirmRestart` | Current hub build, channel and actions |
| `hosts.mode`, `.empty`, `.emptyUpdates`, `.row.<name>`, `.deploy` | Host management and individual hub updates |
| `sheet.newSession.cancel`, `newSession.keepDraft`, `.deleteDraft`, `newSession.prompt`, `.host`, `.project`, `.model`, `.effort`, `.access`, `.options`, `.start`, `.problem`, `.storageProblem`, `.starting` | New session |
| `newSession.project.path`, `.use`, `.create`, `.createFailure`, `.suggestion`, `.recent`; `newSession.model.default`, `.option`, `.recent`, `.provider` (the Recent and provider group headers); `newSession.effort.default`, `.option.<level>`; `newSession.access.default`, `.option`; `newSession.host.option` | New session's pickers |
| `session.model.option`, `.recent`, `.provider`; `settings.launchField.chooseModel`, `settings.model.option`, `.recent`, `.provider` | Model choice in a conversation or launch default |
| `session.effort.default`, `session.effort.option.<level>` | Reasoning-effort choices in the conversation picker |
| `sheet.settings.done`, `settings.openAtUnread`, `settings.alertHaptics`, `settings.hubs`, `settings.leaveDemo` | Settings |
| `settings.notifications`, `settings.needsYouAlerts`, `settings.failureAlerts`, `settings.stopAlerts`, `settings.holdAlerts`; `settings.notifications.allow`, `.denied`, `.openSystemSettings`; `settings.notifications.backgroundRefreshOff`, `.openRefreshSettings` | Settings → Notifications: the switches, where iOS's permission stands, and whether iOS runs Evener in the background |
| `settings.hub`, `settings.hub.reach`, `settings.hub.address`, `settings.hub.version`, `settings.appVersion` | Settings: the hub in use, and this app's version |
| `settings.acknowledgements`, `settings.acknowledgements.list`, `settings.acknowledgement.<name>`, `settings.license`, `settings.license.end` | Settings: the third-party code and its licenses |
| `evidence`, `evidence.header`, `evidence.subject`, `evidence.intent`, `evidence.facts`, `evidence.state`, `evidence.error`, `evidence.note` | A tool call’s evidence page, input, agent intent, outcome and other recorded details |
| `transcript.outgoingMessage`, `evidence.outgoingMessage`, `transcript.agentNote`, `evidence.agentNote`, `whiteboard.now`, `whiteboard.next.<index>` | Agent messages and whiteboard updates in the conversation and full details |
| `tool.showMore` | Show more in a tool's result, arguments or message, where it holds more than is shown |
| `tool.more` | The line that says how many items, fields or results an opened call's short preview leaves out |
| `evidence.files`, `evidence.jump.file.<index>` | A multi-file patch's changed files and their diff destinations |
| `evidence.diff`, `evidence.diff.file.<index>`, `evidence.output`, `evidence.code`, `evidence.parameters`, `evidence.page`, `evidence.arguments`, `evidence.image`, `evidence.openPage`, `evidence.identifiers` | The edit diff, each file in a patch, tool output, a search's facts line (its pattern's place and count), evidence actions, and the row that opens a launch's ids |
| `evidence.copy`, `evidence.copyItem`, `evidence.share`, `evidence.missing` | The Copy menu and its items; Share; the line shown when the call is gone |
| `jobLog`, `jobLog.output`, `jobLog.header`, `jobLog.command`, `jobLog.line`, `jobLog.caption`, `jobLog.jumpToEnd`, `jobLog.copy` | A job's log: everything in it, the scroll view that holds it, the command and state, one line of output, a note under or between lines, the button back to the end, the Copy menu |
| `alert.banner`, `connection.line` | The alert banner; the line that says the hub is out of reach |
| `takeover.credentialRefused`, `.appNeedsUpdate`, `.hubNeedsUpdate`, `takeover.pairAgain`, `takeover.otherHubs` | The screen that says why the hub cannot be talked to |
| `pairing.scan`, `pairing.explore`, `pairing.enterAddress`, `pairing.sheet.cancel` | Pairing |
| `pairing.address.field`, `.token`, `.cancel`, `.connect` | The address sheet |
| `hubs.add` | The hubs list |

A screen that replaces a placeholder keeps the identifiers other tests use
and adds its own under the same first word.

## Look at the design

A debug build carries a gallery of everything in `EvenerDesign`: a mock
Board, a mock conversation, and each part on its own with the palette's
measured contrast.

```sh
ios/scripts/build-app.sh --launch -- -screen gallery
```

Add `-galleryPage conversation` or `-galleryPage parts` to open on another
page, and `-galleryPart contrast` (or any other part) to open the Parts page
there. To save what a screen looks like:

```sh
ios/scripts/capture-screen.sh --appearance dark --out ios/build/screenshots/board.png -- -screen gallery
```

Run `ios/scripts/capture-screen.sh --help` for text sizes, the Duo's two
displays, and capturing without relaunching.

The design boards in `ios/design/boards/` that have sources in
`ios/design/src/` are built from them. After editing a source, rebuild the
boards and commit both; CI runs the check:

```sh
ios/scripts/build-design-boards.py           # rebuild the boards from their sources
ios/scripts/build-design-boards.py --check   # write nothing; name each board that differs
```

## Look at pairing

A debug build opens each pairing screen directly in a scripted state:
`-screen pairing` (the first screen), `pairing-code` (waiting for approval,
with a sample code), `pairing-manual` (address entry), `pairing-scanner`, and
`hubs` (the hubs list with sample hubs). `-pairingState <name>` picks a
variant, such as `expired` or `unreachable`; `PairingDebugScreen` lists them.
To capture them all, in light and dark and at the default and the largest
text size:

```sh
ios/scripts/capture-pairing-screens.sh --simulator "Evener Native Pro"
```

`-screen pairing-live` is the real thing: it pairs with a hub over the
network, saves it in the Keychain, and lists the saved hubs afterwards.

## Render the app icon

```sh
swift ios/scripts/render-app-icon.swift
```

This writes the light, dark and tinted icons into the asset catalog's
`AppIcon.appiconset`. Pass a directory to write them there instead.

## Where things are

See [AGENTS.md](AGENTS.md) for the module layout and the rules the code
follows, [the product docs](../docs/product/README.md) for what the app
does, [the design](../docs/superpowers/specs/2026-12-01-evener-ios-native-design.md)
for the app's original design and why (the product docs and the app hold
where it differs, as with Transcript verbosity), and [the design system
guide](design/README.md) for how it looks: the design boards and how they
map to `EvenerDesign`.
