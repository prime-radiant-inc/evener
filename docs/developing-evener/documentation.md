# Writing and checking Evener documentation

Start with the task a reader wants to finish. Find the code that implements it,
then try the procedure from the reader's starting point. The public guide follows
`main`. A design can explain a decision, but only the implementation and its
checks tell you what readers can do today.

## Choose the source

| Reader's question | Where to edit |
| --- | --- |
| What can I try before installing? | [Product pages](../../docs-site/site/) and their [Vue components](../../docs-site/.vitepress/theme/components/) |
| How do I get a result I can check? | [Your first task](../getting-started.md). Keep the repository [README](../../README.md) short and link to the guide. |
| What happened to my work? | [Daily work](../daily-work.md) for actions, [concepts](../concepts.md) for lifetimes and ownership, and [troubleshooting](../troubleshooting.md) for recovery |
| How do I monitor background work? | [Running jobs](../../internal/bundled/skills/running-jobs/SKILL.md) for agents and [job control](../internals/job-control.md) for job, watch, and delegate contracts |
| Which setting wins? | [Configuration](../configuration.md) and the relevant [operating skill reference](../../internal/bundled/skills/operating-evener/references/). Check each subsystem's scope, trust rules, merge order, and reload behavior. |
| How do I extend Evener? | [Extensions](../extensions.md) helps readers choose. Put authoring, invocation, verification, and removal in the guide for the chosen mechanism. |
| How do I run or control Evener from another program? | [Automation](../automation.md) for recipes, [CLI](../cli.md) for flags and exits, and [integrations](../integrations.md) for the first client |
| How do I operate a hub or change versions? | [Hub](../evener-hub.md), [remote operations](../evener-hub-remote-operations.md), and [upgrading](../../UPGRADING.md). Check recovery before recommending a backup or retry. |
| How do I change Evener itself? | [Developer guides](README.md) for procedures, [internals](../internals/README.md) for implementation, and [product](../product/README.md) for contracts and intent |

Give each rule one home. Link to it where readers need it. The publisher serves
the same operating references that the built-in skill loads. Read the
[skill index](../../internal/bundled/skills/operating-evener/SKILL.md) before
moving a reference. Keep its agent instructions usable without a browser and
its examples readable on the site.

Keep one-off specs out of the repository root. Put active designs in
`docs/superpowers/specs/` and local reports in the ignored `.superpowers/`
directory. When a feature ships, document its behavior in the owning guide
and point callers there. Retire superseded drafts. [Git keeps the history](../superpowers/README.md#what-is-here).

For AppWire, change the [catalog](../../appwire/protocol.go) or the
[reference template](../../internal/appwiredoc/protocol.md.tmpl), run
`make generate`, and inspect the diff. Check examples against a client test.
Explain how to authenticate, identify a request, handle partial results, and
recover after a disconnect before sending readers to a method table.

## Write the path through the product

Give a new user one route from installation to a checked result. Put alternatives
beside the step where the choice matters. Say which terminal, host, and directory
to use. Separate shell commands from prompts. Explain costs, access, and changes
to files before the reader commits to them. End with an independent check and a
way back if it fails.

Keep the website focused on that first visit. Show what a visitor can do with
the scripted demo before asking them to install anything. Label the simulation.
The install page covers four actions — install, start the hub, connect a model,
and give it a task. Link to the guide for exceptions, inspection of the installer,
and the snapshot build. State which binaries people can download and when they
must build from source. Verify distribution, license, and provider claims before
publishing them.

Use one idea per section. Follow the [Harbor design system](../web-ui/design-system.md)
in light and dark. Use Inter for navigation, headings and prose, and JetBrains
Mono for commands. Keep the page and sidebars on the same paper. Use blue
for links and selected controls. Give every status a text cue. The drawing on the home
page explains how an evener shares a load between horses. It makes no claim
about how the project got its name.

## Verify the change

1. Check commands, defaults, and error paths against the parser and focused
   tests. Parse complete configuration and protocol examples. Label fragments.
   For a model task, run the fixture and acceptance check separately. Say
   whether you used a scripted provider or ran a live session.
2. Follow the [publisher instructions](../../docs-site/README.md). Inspect
   the rendered page, navigation, search results, and Markdown export. Look
   for missing tables, unexpanded components, stale screenshots, and links
   that lead away from the next step. Keep historical material out of search.
3. Review the first path as a newcomer. Can you find the prerequisites, tell
   who acts, understand each term, and recognize success? Review the reference
   as an implementer. Can you tell when work ends, what persists, and which
   operations you can repeat safely? Check the lead and each caveat against
   the evidence. Cut repetition and use the same name for each control.
4. Record each substantive finding with the section, consequence, evidence,
   and correction. Recheck affected examples and links after editing. If you
   reject a finding, show why. A passing build cannot establish that the
   instructions work.
