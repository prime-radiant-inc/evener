# Evener’s visual voice

Evener should read like a colleague’s well-kept work notes. You can find your place, follow a sentence and inspect the evidence beside it. When a step fails, you should be able to look up from something else and see **what failed, what that changes and whether anyone needs you**.

This is the design standard for the hub in a browser, the SwiftUI iPhone app and the React Native Android development client. The platform guides own their controls and navigation. This guide settles questions of visual hierarchy, type, spacing and emphasis. It describes the target; a screenshot, a token name or a gallery shows what a particular build does.

Download the [HTML specimen](visual-voice-specimen.html) from GitHub, or open it from a checkout in your browser. It works offline. Read a short conversation, open its action break, then compare a healthy run with a failed one. The session content is fictional.

## Type: one voice for the conversation

**Two sizes in the transcript. One regular weight.** Read what either person said in upright serif. Read the work beneath it in smaller sans. Within that work, italic means *why the agent called the tool*; upright tells you what it did. Mono preserves the characters someone may need to copy.

| Role | Web size / line¹ | Use it for | Native equivalent |
| --- | --- | --- | --- |
| Reading | 17 / 26, regular serif | What either person says: messages, updates, questions and the words being composed. | Scaled system serif body; on iPhone, Body (17 pt at the standard setting). |
| Work | 14 / 20, regular sans | Counts, intents, tool summaries, timestamps, waits, controls and their labels. Metadata uses this same size. | One scaled system sans style, quieter than the reading body. |
| Place, outside the transcript | 26 / 32, regular serif | One title for the Board, session or document you opened. | Scaled serif title. A compact navigation bar keeps its native title. |

¹ Size and line height in CSS pixels at the default setting. Scale with the reader. Use spacing, placement and secondary ink to distinguish a time from a label. Links inherit the size and weight of their sentence. A question or a failure consequence stays at reading size.

- **Web:** Source Serif 4 for Reading and Place, Schibsted Grotesk for the interface, JetBrains Mono for literals. **iPhone:** the system serif (New York) for Reading and Place, SF for controls, system mono for literals. **Android:** use the corresponding platform serif, sans and mono. Honor an explicit reading-face preference. Both speakers keep one reading voice.
- **Literal or language?** In “Couldn’t write `preview.json`”, only the filename is mono. Commands, code, diffs, exact output and opaque identifiers qualify. Use the Work size for an evidence block; optically match an inline literal to the sentence. A time, a count, a tool’s human-readable intent and an entire error explanation are not code.
- **Italic has a source.** Set the tool call’s explicitly recorded intent in the real italic cut of the Work face, at the same size, weight and ink as its upright tool summary. If no intent was recorded, show the upright tool summary alone. Preserve emphasis the author put in a message. The transcript has no paragraph-level “aside” marker: progress updates, waits and timestamps stay upright.

## Space: show what belongs together

Use one leading text edge per column. A status mark or chevron may sit in a narrow gutter; a wrapped line starts under its first word. Give prose about **60–70 characters per line** when there is room. On a phone use the available measure; on a wide screen let the unused space stay empty. Long prompts wrap in the reader. A preview uses an excerpt with a way to read the whole thing; a paragraph is never a display title in a hovercard.

| Gap at default size | Relationship |
| --- | --- |
| 4 | Name to its reason or timestamp; the parts of one thought. |
| 8 | Icon to label; paragraph to paragraph in one message. |
| 12 | Inset for disclosed evidence; space between sibling rows. |
| 16 | Phone content margin; space between a message and its supporting group. |
| 24 | A change of speaker or a new section in a pane. |
| 32 | Major regions on a roomy canvas. |

Use CSS px on web, pt on iOS and dp on Android as starting units. Safe areas, text growth and reach can require more room. Compact mode may close a **gap** one step; keep type, line height and touch targets readable. Group first with proximity, then alignment. A fine rule can mark a break in the story. A surface can hold something the reader edits or inspects. **One boundary per object.** Avoid stacking panel, card and code-box borders around one result.

## A transcript under load

1. **Let a run of replies read like paragraphs.** Set a sent message apart by position or its native chat shape. Leave the received reply on the reading edge. Skip the speaker stripe, repeated “Agent:” labels and boxes around successive replies. Name a different agent when they take over or when the speaker would otherwise be ambiguous. Keep the author available to assistive technology for every message. A timestamp does not identify a speaker.
2. **Let the work between updates be a pause.** Start “4 actions” at the reading edge. Open it to see each *recorded intent*, then its upright tool summary, then the arguments and result. All use the Work size. Keep secondary text legible. At every level put one small outline chevron at the trailing edge of the first line: right when closed, down when open. Indent the nested **words**; keep every mark in the same column. The whole row opens by touch or keyboard and exposes its expanded state. A recorded wait is a separate sentence; its job link goes to the job.
3. **A consequence earns emphasis.** Leave a failed step’s scope and impact visible at the summary level. Show one failure mark and a plain sentence; name who can act and what they can do when known. Keep long diagnostics in the disclosure. Cluster repeats by common cause only when the record supports it. Different failures with different consequences stay distinguishable. A tool failure the agent recovered from is history, not a standing request for help.

**Time marks a pause.** Put one upright Work-size time in the reading column after a long gap or at a day change. Skip the column of ages beside consecutive messages. Exact times belong to individual messages: let a reader reveal them in place or open message details by touch, keyboard or screen reader. Hover alone is insufficient.

| Same session, different outcome | What is visible before opening details |
| --- | --- |
| Healthy | “The revised preview is live.” Below: “20 checks passed” and “Published preview”, both inspectable. No success banner. |
| Failed publish after the same checks | **Publish failed.** “The previous preview is still live. Sign in to the preview service before publishing again.” Below: “20 checks passed” and “Publish output”. The expanded output contains the literal `401 Unauthorized`. |

The second example assumes the previous preview was verified. If its state is unknown, say so. If automatic recovery is underway, say what is retrying instead of asking the person to retry it too. Preserve the chosen detail level, the evidence and the user’s place. Volume changes how much is shown, never the typographic language.

## Outside the transcript

On a wide workspace the open session gets the Place title. The session list and inspector use Work headings. On a phone, the Board can take the Place title when it is the destination. Extra screen width buys room for context, not three equally loud pages.

- **Board and sidebar:** borrow the iPhone Board’s best move: a stable mark gutter, one session name, one line explaining why it matters, then quiet context. Align names across rows. Let long reasons wrap at large sizes. A new reply needs one unread mark, not a bold title, bright age and badge saying the same thing.
- **Overview, tasks and settings:** align names and values. Show a count when it helps a choice; keep a required zero legible without promoting it to a badge. Use a short file name in a list and keep the full path available in detail. A selected tab, a section name and an empty-state explanation should not all compete to be the heading.
- **Inspector and composer:** keep the working surface neutral. One layer can detach the inspector from its surroundings. A field must look editable and focused; its edge does that job. A quiet status immediately above it should add information the person needs there, rather than mirror the last line of the transcript.

## Color, shape and access

Cool neutral ground, clear ink, restrained indigo. Save the accent for selection, focus and the primary action. Keep sent-message position and speaker identification when color is unavailable. Amber means a person is needed; green means verified activity; red marks failure or a destructive act. Completion usually needs words alone. A status word or distinct glyph must survive grayscale. Keep the text of an error in ordinary reading ink; spend the red on its mark. A pill belongs to a control or an independently meaningful state, not every noun. Motion reports a real change; respect reduced motion.

**Make the destination clear without brightening the whole sentence.** A navigation row in a list of destinations already looks operable. A link inside prose needs a cue beyond color: a small attached destination glyph or a restrained underline. Use one quiet link ink per theme for files, jobs, URLs and visited links. The glyph in “Waiting for the publish job” takes the ink of the linked words; a disclosure chevron takes the ink of its row. Keep keyboard focus unmistakable.

Use the same glyph for the same action across clients; use a platform-native drawing of that glyph. Put glass or elevation on controls that float over work. Words and evidence need a steady ground even when content scrolls behind the controls.

Keep ordinary text, including metadata, at **4.5:1** contrast or better against its actual surface in both themes. Meaningful icons, focus indicators and control boundaries need at least **3:1** against adjacent colors. Respect Increased Contrast, reduced transparency, browser zoom, Dynamic Type, Android font scale and independent code-size settings. Use visible keyboard focus, named controls and a disclosed/collapsed state a screen reader can announce. Let phone rows grow before they truncate. Give stand-alone actions separate targets: **44 pt on iOS, 48 dp on Android, 44 CSS px on touch web**. A link within a sentence follows the text as it wraps. Wide code can scroll inside its own block; the whole page must not pan sideways.

## The review proof

Review the same session on a wide screen and a narrow phone, in light and dark, at default and enlarged text. Open a group of wrapping intents and one tool inside it. Does the reply still catch your eye first? Can you run your eye straight down the chevrons? Sample the reply, link, intent, summary and time: two sizes, one regular weight, italic only on the recorded reason or the author’s emphasis. Read three successive updates and follow the job link in its sentence. Then put one failure after twenty completed actions. Find what failed and what still works before opening the evidence. Reach and leave that evidence without losing your place.

For platform mechanics see the [web style guide](../web-ui/design-system.md), [iPhone design gallery](../../ios/README.md#look-at-the-design) and [React Native design guide](../../mobile-native/DESIGN.md).
