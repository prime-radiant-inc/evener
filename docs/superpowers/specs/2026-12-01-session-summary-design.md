# Session summary: progress first

A person inspecting a session should immediately see what it is waiting for and how much work remains. Keep the title hover card and the Overview About sidebar at their existing widths. Use the same grouping and ordering for shared facts; preserve their different data owners and interactions.

## Approaches

Three design critiques identified a mismatch between the content and the equal-width grid: Tasks reserves half a row for a short fraction while the subagent count wraps. A wider panel would cost transcript space; tighter type would make the same hierarchy harder to read. Use the interior width for progress and keep two columns only for short usage values.

## Layout and behavior

- Keep the existing header and goal treatment. Follow with progress: `Subagents   5 running, 116 done` on a single line at the supported widths. The 116 includes 113 completed and three failed agents; plain text carries no success implication. Keep the task fraction with its current task, ahead of usage. Do not change outcome reporting, session state, or the Agents tab.
- Keep context, cost, and tokens together. Remove Failed tools from these two displays. Move active Work time beside Started and Updated in one block. Distinguish age from work duration and omit unknown measurements.
- Present Repo immediately above Branch in the workspace. Use Git identity, never the project label or a guessed directory basename. If the branch is known but the repo cannot be identified, explicitly show that Repo is unavailable and retain the branch. Keep full names accessible in About; bound the hover on short viewports.
- Leave the hover read-only, keep the sidebar's copy controls and goal editor, and preserve explicit session scope, offline behavior and absence of a thread subscription on hover.
