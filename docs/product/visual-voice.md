# Evener’s visual voice

Evener should read like a colleague’s well-kept work notes. You can find your place, follow a sentence and inspect the evidence beside it. When a step fails, you should be able to look up from something else and see **what failed, what that changes and whether anyone needs you**.

This is the design standard for the hub in a browser, the SwiftUI iPhone app and the React Native Android development client. The platform guides own their controls and navigation. This guide settles questions of visual hierarchy, type, spacing and emphasis. It describes the target; a screenshot, a token name or a gallery shows what a particular build does.

Download the [HTML specimen](visual-voice-specimen.html) from GitHub, or open it from a checkout in your browser. It works offline. Compare two treatments of the same passage, then inspect a healthy run and a failed run. Both use fictional session content.

## Type: one voice for the conversation

Both people write in the **same upright sans**. Identify the speaker with a name, position or native message treatment, never by changing the alphabet halfway down the page. Use one serif title to say *where I am*. Use mono where the exact characters matter. A normal screen should be recognisable as Evener with the logo covered.

| Role | Web size / line¹ | Use it for | Native equivalent |
| --- | --- | --- | --- |
| Place | 26 / 32, semibold serif | The title of the Board, session or document you opened. One per reading surface. | Scaled serif title. A compact navigation bar keeps its native title. |
| Reading | 16 / 24, regular sans | Your message, the agent’s reply, questions, explanations, the composer. | System body; on iPhone, Body (17 pt at the standard setting). |
| Work | 15 / 20, regular sans | Intent, disclosure, control, row label. Semibold for a section or row name. | System subheadline or control style with the same relative prominence. |
| Note | 13 / 18, regular sans | Age, owner, count or receipt attached to something you can already identify. | System footnote; tabular digits for figures you compare. |

¹ Size and line height in CSS pixels at the default setting. Implement relative to the reader’s text setting. These are roles, not four fixed heights. **A count that *is* a control uses Work; a count beside a label uses Note.** A question or an error never shrinks to Note because a row is busy.

- **Web:** Schibsted Grotesk for the working surface, Source Serif 4 for Place, JetBrains Mono for literals, with system fallbacks. **iPhone:** SF, New York and the system mono. **Android:** use platform sans, serif and mono. Match the apparent size and order, not identical pixels. A dedicated document reader may use serif body throughout. An explicit reading-face preference wins in its scope.
- **Literal or language?** In “Couldn’t write `preview.json`”, only the filename is mono. Commands, code, diffs, exact output and opaque identifiers qualify. Use the Work size for an evidence block; optically match an inline literal to the sentence. A time, a count, a tool’s human-readable intent and an entire error explanation are not code.
- **Emphasis:** regular text carries the story; semibold picks out a name or a consequence. Preserve an author’s meaningful *emphasis*, acronym, code or heading structure. The interface never italicises a whole class of entries, uppercases a section label, or turns every heading in a reply into another page title. Use sentence case; skip the label above the label.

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

Use CSS px on web, pt on iOS and dp on Android as starting units. Safe areas, text growth and reach can require more room. Compact mode may close a **gap** one step; keep type, line height and touch targets readable. Group first with proximity, then alignment. Add a hairline where neighboring rows would otherwise be hard to track, or a surface where someone edits or inspects something. **One boundary per object.** Never draw rules on either side of an action count or stack panel, card and code-box borders around one result.

## A transcript under load

1. **Conversation is the reading line.** Keep who said what apparent, then give the actual words the strongest continuous ink. Put the age with the speaker or receipt; it should never strand the eye across a wide pane. Message actions share one quiet group.
2. **Routine work is a supporting line.** A leading disclosure such as “20 checks passed” sits below the sentence it supports. One call can simply name its intent. In richer detail modes render every requested step, upright, with the same margin. Expanding a step reveals the actual command, diff or output directly underneath. Expanding and opening a file are separate actions. Never replace evidence with a confident paraphrase.
3. **A consequence earns emphasis.** Leave a failed step’s scope and impact visible at the summary level. Show one failure mark and a plain sentence; name who can act and what they can do when known. Keep long diagnostics in the disclosure. Cluster repeats by common cause only when the record supports it. Different failures with different consequences stay distinguishable. A tool failure the agent recovered from is history, not a standing request for help.

| Same session, different outcome | What is visible before opening details |
| --- | --- |
| Healthy | **Agent:** “The revised preview is live.” Below: “20 checks passed” and “Published preview”, both inspectable. No success banner. |
| Failed publish after the same checks | **Publish failed.** “The previous preview is still live. Sign in to the preview service before publishing again.” Below: “20 checks passed” and “Show publish output”. The expanded output contains the literal `401 Unauthorized`. |

The second example assumes the previous preview was verified. If its state is unknown, say so. If automatic recovery is underway, say what is retrying instead of asking the person to retry it too. Preserve the chosen detail level, the evidence and the user’s place. Volume changes how much is shown, never the typographic language.

## Outside the transcript

On a wide workspace the open session gets the Place title. The session list and inspector use Work headings. On a phone, the Board can take the Place title when it is the destination. Extra screen width buys room for context, not three equally loud pages.

- **Board and sidebar:** borrow the iPhone Board’s best move: a stable mark gutter, one session name, one line explaining why it matters, then quiet context. Align names across rows. Let long reasons wrap at large sizes. A new reply needs one unread mark, not a bold title, bright age and badge saying the same thing.
- **Overview, tasks and settings:** align names and values. Show a count when it helps a choice; keep a required zero legible without promoting it to a badge. Use a short file name in a list and keep the full path available in detail. A selected tab, a section name and an empty-state explanation should not all compete to be the heading.
- **Inspector and composer:** keep the working surface neutral. One layer can detach the inspector from its surroundings. A field must look editable and focused; its edge does that job. A quiet status immediately above it should add information the person needs there, rather than mirror the last line of the transcript.

## Color, shape and access

Cool neutral ground, clear ink, restrained indigo. Use indigo for links, selection, focus and the primary action. A native sent-message bubble may also use indigo to distinguish your words; keep its position and speaker identification when color is unavailable. Amber means a person is needed; green means verified activity; red marks failure or a destructive act. Completion usually needs words alone. A status word or distinct glyph must survive grayscale. Keep the text of an error in ordinary reading ink; spend the red on its mark. A pill belongs to a control or an independently meaningful state, not every noun. Motion reports a real change; respect reduced motion.

Use the same glyph for the same action across clients; use a platform-native drawing of that glyph. Put glass or elevation on controls that float over work. Words and evidence need a steady ground even when content scrolls behind the controls.

Keep ordinary text, including metadata, at **4.5:1** contrast or better against its actual surface in both themes. Meaningful icons, focus indicators and control boundaries need at least **3:1** against adjacent colors. Respect Increased Contrast, reduced transparency, browser zoom, Dynamic Type, Android font scale and independent code-size settings. Use visible keyboard focus, named controls and a disclosed/collapsed state a screen reader can announce. Let phone rows grow before they truncate; give separate actions separate targets: **44 pt on iOS, 48 dp on Android, 44 CSS px on touch web**. Wide code can scroll inside its own block; the whole page must not pan sideways.

## The review proof

Review the same session on a wide screen and a narrow phone, in light and dark, at default and enlarged text. Start with twenty completed actions, one failure and a long filename, then open the evidence. Can you read the conversation straight through? Find the one failed operation and what still works without opening anything? Reach and leave its evidence with a keyboard or screen reader without losing your place? If the fix for a crowded row is another font, tint or badge, remove a competing signal first.

For platform mechanics see the [web style guide](../web-ui/design-system.md), [iPhone design gallery](../../ios/README.md#look-at-the-design) and [React Native design guide](../../mobile-native/DESIGN.md).
