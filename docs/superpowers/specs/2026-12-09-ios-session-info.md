# iPhone Session info

A session has one place to read and change its properties. **Session info** replaces About and the session-specific settings sheet. **Session details** remains the directory for Agents, Jobs, Tasks, Files and the other sections. App Settings, Board project and pin-section management, and composer slash commands keep their existing behavior.

## Entry points

- Put **Session info** first in the transcript’s existing sections menu and in the section switcher. Keep the directory and each direct section shortcut. Remove the separate settings gear from the phone toolbar and Duo rail. Back and Close keep their normal inspector behavior.
- The Board row’s session shortcut opens the same Info page for that row without selecting its conversation. Closing it returns to the Board. Every edit or command targets the inspected session, including when a link opened a different session from the selected one.

## What a person can do

| Value | Interaction |
| --- | --- |
| Name | Tap the title or pencil. The title itself becomes the field. Return or Done submits a changed, nonblank name once; Cancel leaves the old name. Info stays open. |
| Goal | Tap the objective or **Add a goal**. Edit multiline text in that spot. **Set goal** submits; **Clear goal** removes an existing goal when the edit is empty. Return adds a line. Typing, cancelling, or leaving focus must never start the agent. Show the hub’s reported status; setting a different objective can make it active again. |
| Model | Tap the displayed model to open the existing searchable catalog for this session’s host. Selecting applies and returns to Info. No Apply button. |
| Reasoning effort | Tap the value for a native menu of the model’s reported levels. **Model default** is a distinct selection, even if it currently resolves to the same level as an explicit choice. |
| Pinned section | Show the current section, or **Not pinned**. Choose a section or unpin directly. Only **New section…** reveals a name field and **Create & Pin**. Keep Info open after the change. |

Show known but uneditable values as facts. Use the existing availability rules. A failed edit shows the error, preserves the draft or previous selection, and lets the person retry. Editing Info never touches the composer draft. Use standard SwiftUI controls, current semantic colors and Dynamic Type; give a long value room to wrap.

Keep the context meter, working directory (opens Files), host, repository link and branch visible. Keep Share web link when available. Put usage, cost, access, plugins, failures and session ID under **Technical details**. Do not repeat model or effort there.

## Commands stay separate

One labeled **Session actions** menu offers the existing eligible commands: Fork a side session, Compact context, Clear context, Shut down, Force shut down, Archive, and permanent Delete. Reuse current capability checks, confirmations and post-command destinations. In particular, keep Archive’s selected-conversation and stopped-session checks: a linked conversation or Board Info page must not gain that command. The Board’s own Archive and Restore stay where they are. Destructive commands must not fire when the menu opens or an action is cancelled.

## Implementation and acceptance

Use the existing Overview navigation stack and its session scope. The pieces live in `ios/Packages/EvenerUI/Sources/EvenerUI/{Overview,Board,Transcript}`: `OverviewAbout.swift`, `OverviewSheet.swift`, `OverviewParts.swift`, `BoardManagementSheet.swift`, `BoardSessionRow.swift`, `SessionSettingsRows.swift`, `ConversationChrome.swift`, and `SessionCommandSheet.swift`. Reuse `SessionScope` and `BoardOrganization` mutations; no new protocol, persistence, settings framework, or dependency. Update `ios/README.md` and any current product guide that still sends people to the gear.

Adapt the existing Board rename, goal/draft, section navigation and Archive UI checks to exercise the real new route. Prove the goal does not commit on cancel or blur and does commit on **Set goal**. Inspect model, effort and pin in the simulator; add a focused assertion where an existing check doesn’t protect a changed behavior. Compare the running Pro screen with the approved mock and smoke-check the existing Duo layout. No new UI test matrix, snapshot suite, or release tag.
