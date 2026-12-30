# Shared notes

The Notes panel contains your note and the agent's note.

On mobile, scrolling into the conversation tucks the collapsed summary away,
whether you start at the top or at the latest turn. Reverse your scroll to
bring it back at the current reading position. It also returns at the top.
Opening Notes keeps the panel visible while you edit.

Both notes are whiteboards: short texts that keep their line breaks. When a
note is saved, the server removes terminal control characters, turns `\r\n` and
`\r` into newlines, collapses spaces within each line, drops blank lines at the
start and end, keeps at most one blank line in a row, and limits the note to
1000 characters, without leaving a space or line break at the end. The web
Notes panel and the phone's Notes & links sheet show the saved lines as
written. The web's collapsed notes summary keeps the lines but clamps to three.
Link labels are single-line, so their line breaks become spaces.

The session publishes both notes and the link list as [one saved snapshot](../../agent/internal/notes/state.go).
While a save is pending, `notes_read` and the agent's context still see the
previous snapshot. A failed save leaves that snapshot in place.

The model sees both notes in its shared-notes context and in `notes_read`
output as `Human:` and `Agent:` fields. Continuation lines of a multi-line note
are indented under their label, so a line written as `Agent: ...` cannot read
as a separate field. The message that tells the agent you changed your note
starts `human updated their whiteboard:` and indents the note's continuation
lines the same way it indents the labeled fields. The web
transcripts show that message as the agent received it. The phone's
row for it removes the indent and shows your note as saved. When the agent
updates its own note or the link list (`notes_agent_set`, `urls_add`,
`urls_remove`) with no concurrent human change, the `notes-context` snapshot is
still recorded in the transcript for **Shared notes updated** rows, while model
requests omit the redundant self-echo until compaction folds history and
re-projects the current shared notes.

The agent's note is a capsule of the session for a manager checking in. The
agent writes it in plain words, in three parts on their own lines: a short
paragraph with the mission and what is done so far, a line starting `Now:` with
what it is doing, and one or two lines starting `Next:` with what is left. Each
update replaces the whole note. The agent sets it with `notes_agent_set`
once it understands the task, updates it when a phase finishes, the plan
changes, or it is blocked, and brings it up to date before its final report.

When the session can add links, the agent also adds each GitHub pull request
it opens, updates, reviews or merges, and other links you should look at,
to the Overview sidebar's Links tab, each with a short label.
A link may be an `http(s)` URL or a file inside the session's served roots:
its working directory, its retained artifacts directory, and its scratch
directory. The Links tab, `urls_add` rows and transcript prose open those file
links in the document pane through the hub's document route, because browsers
refuse top-level navigation from an `http(s)` page to `file://`; a file link
outside those roots is refused, and so is one whose path cannot be resolved,
such as a broken symlink. A file that does not exist yet can still be linked.

Editing your note changes a shared draft for that session. Multiple open panels show the same draft. Leaving the editor schedules a save **10 seconds later**; focusing any editor for the same session cancels that delay. Saving also notifies the agent and may wake an idle agent.

The expanded panel collapses from its header, from **Escape** while focus is inside it, or by pressing anywhere else in the pane. A press on the other notes panel for the same conversation leaves both open, and a selection dragged out of the panel does not collapse it. Escape closes without leaving the field, so it saves nothing; pressing elsewhere means you left the field, so the scheduled save below still runs.

Closing a panel without leaving the field does not save. The draft remains available when you reopen it in the same browser session. If you already left the field, its scheduled save survives closing the panel.

A saved response only acknowledges the draft that was submitted. Typing while an earlier save is pending cannot be overwritten by that response. Notes preserve whitespace and Unicode exactly as returned by the server.

If a save is refused, the panel keeps your draft and shows the error. Edit or refocus and leave the field to schedule another attempt. An uncertain transport outcome stays in the durable outbox and reconnects using the same request identity, rather than sending a second independent notification. A blocked outcome waits for session recovery. Submitted drafts survive reload through that outbox; edits not yet submitted are browser-memory drafts and do not survive a full reload.

Tabs of one browser share that outbox, and any of them can send the save. A tab that shows a waiting save it did not send keeps showing it until the save no longer waits and the session's note has arrived; it then shows the session's note, without calling the save its own, and follows later changes. A save that merely disappears from the outbox is not reported as saved, and text typed in a tab is kept until the session holds it; text typed over such a save becomes an unsaved draft once the save is settled. A canceled or refused save shown in another tab ends the same way once a newer save replaces it.

A save that falls due waits until the session is open, connected and takes notes, and is then sent once, unless the session changed during the wait as described below. The iPhone app sends a kept note under the same condition. The words stay in the draft meanwhile, and the panel says "Not saved yet." instead of an error; focusing the editor takes the waiting save back, so only the newest words are saved. A waiting save survives closing the panel but, like other unsent edits, not a full reload. A session that has ended or was deleted refuses the save instead.

A waiting save belongs to the conversation and the note it fell due against. If the conversation is cleared during the wait, the save is not sent into the new one: the draft keeps its words and the panel says "Not saved. This conversation was cleared." If your saved note is changed on another device or in another tab during the wait, the newer note stays, the draft keeps its words, and the panel says "Not saved. The note was changed elsewhere." A session's note that already holds the draft's words, or those of its own earlier save, is no such change. Neither notice is final: leaving the editor again, with or without an edit, schedules a new save into the conversation as it is then. A session this tab has not read when the save falls due gives no conversation to compare, so the save goes to the one it reads. A change during the 10 seconds before the save falls due does not stop it.

The panel's error gives the hub's own reason when it refused the save. A failure in the browser itself is reported without its technical text.

While a session cannot take notes, its panel is read-only: it continues to show saved notes, and a draft that differs from your saved note stays readable in its place, with the error if its save failed. The collapsed summary follows the same rule. A draft with every word removed leaves the saved note in view. When the session takes notes again, the editor returns with the same draft. Links live in the Overview sidebar's Links tab.

## Transcript updates

Web and native render internal `notes-context` snapshots as **Shared notes updated**.
Conversation hides them even with System events enabled. At other levels, the
System events setting controls visibility. Failed or interrupted turns never
bring a hidden snapshot back.

Snapshots start folded at every level, including Activity and Full. Opening one
shows its complete literal text, preserving the shared-notes framing, whitespace
and links. Each client remembers explicit expansion by session and item through
remounts. Native keeps list-row text bounded and reads the complete snapshot from
retained canonical turns only when expanded. If the canonical lookup misses,
native preserves the available row text. Web keeps snapshots separate from
grouped lifecycle notices. Your saved note messages remain visible at every level,
and the Notes panel stays available
independently of transcript display settings.

The agent's own whiteboard updates (`notes_agent_set`) are ordinary tool steps.
On the web, opening one leads with the saved note as written, with its line
breaks (the call's `note` argument until the result settles), in place of the
raw `{intent, note}` JSON and the "Agent note recorded." confirmation. Other
argument blocks still render when they carry something: a differing intent,
unknown keys, or undecodable argument text. A cleared note keeps its one-line
row and has no body unless one of those blocks renders - or the registry's
repetition nudge does. A repeated identical update still shows that nudge below
the note, so the step never hides the diagnostic.

A call whose note is unknown and which has nothing else to show (no differing
intent, no leftover arguments, no output) paints the arguments it sent, so a
failure after the call consumed its `note` still shows the note it asked to
store - on the web and on the phone, from the one `agentNoteBody` decision
(`appwire-client/typescript/housekeepingSteps.ts`). Neither surface paints
that note as the whiteboard note; the row's own words and the error line say
what happened.

The row's words follow the note the call left, by one rule the body and the
words share (`noteLeft` in `appwire-client/typescript/housekeepingSteps.ts`):
the stored note the result carried, else the `note` the call asked to store. A
call that failed cleared nothing: one whose `note` the registry rejected
(missing, or not a string) reads as an update and its body shows the offending
argument, and one the registry rejected past that check, or that errored, keeps
the tool's usual action however its arguments look, its body painting the
arguments it sent (above). A row whose call's arguments are not retained reads
the stored note the result carried, so a whiteboard the
call emptied still reads as cleared - in the step's line and in a run's line, on
the web and the phone alike. A run's line reads the step's own decision rather
than deciding again.
