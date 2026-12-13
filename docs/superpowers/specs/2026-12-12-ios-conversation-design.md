# Reading an iPhone conversation

A reader should see the conversation first, check when something happened without opening it, and find current work in one place. Use the existing Swift app and the times it already receives. Do not change the hub, the web client, or the meaning of a turn.

## Approaches

Right-aligned times under each message would be easy to find but cost a line per message. Jesse chose the Messages interaction instead: pull left to reveal times for sent messages, replies and action groups. Letting go restores the full reading width. The gesture must coexist with reading vertically, scrolling code sideways, selecting text and navigating back. VoiceOver users should be able to read the same times without a drag.

## Transcript

A run of adjacent ordinary actions gets one expandable count even when the agent resumed in another turn or paused between calls. Eleven actions, an unread divider and three more actions remain two groups. Messages, decisions, notices and failures still stand on their own. Preserve the order of calls and thoughts, the reader's place and Find's ability to reveal a match inside a fold.

Use the recorded time once per message, even across a long Markdown reply. A group takes the time of its first call. Omit unknown times. Keep calendar context across days without filling the resting view with clocks. Give folded thoughts and neighboring intent lines the same reading-size adjustment.

## Conversation frame

Show current work once at the top, using the Board's reason for working or waiting and retaining access to the relevant activity. Keep the live thread's attention, failure and recovery controls. The title still yields space while reading history. On the Duo, align the center of Send with the next-session control in the system rail. Preserve the floating control on other layouts, the draft, multiline composition and keyboard clearance.

## Qualification

Exercise the native projection and the app on the Pro and on the Duo closed, open and rotated. Check both the default and minimum reading sizes. Ship the verified main revision to internal TestFlight with new testing notes.
