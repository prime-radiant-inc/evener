# HTML app session boundaries

This narrows the [original HTML app design](https://github.com/prime-radiant-inc/evener/blob/d9b0fd5ae7c979b0ab6d6012a5a91b924ff8aba3/display-html.md). A person can publish and revisit an app in a conversation. An unattended run spends no context on that workflow.

## Approaches

Shipping both tools together gives the agent immediate feedback, but ties preview storage and rendering to a browser request broker. Jesse chose two changes so previews can stand alone and the debugger can get its own review.

## Preview contract

- Only an interactive root session with an eligible local project gets an apps directory, sandbox grant, environment variable, tool schema and authoring guide. Apply the same rule on resume. Check one-shot runs, non-interactive servers, schedules and delegates at the model boundary.
- Keep each successful display tied to its recorded bytes and session. Editing, reloading and forking preserve earlier versions. Historical reads do not grant authoring tools.
- The authorized [web viewer](../../product/html-viewer.md#interactive-preview) runs a visible preview only after verifying that the browser enforces the connection allowlist. Otherwise it automatically shows inert source. No deployment switch controls previews.
- Preserve desktop expansion, phone controls and keyboard focus. The preview change needs no inspection API, prompts or background traffic.

## Inspection contract

The second change adds `debug_html` for eligible sessions. Only opted-in conversations with a preview should request inspections. Use a fresh, hidden frame for the recorded version. Bound the result and the wait. Leave the visible app alone. Browser restrictions do not guarantee network isolation.

## Evidence and scope

Record one tour covering creation, revision, expansion, reload, fork, phone layout and the actual unattended provider request. Add isolated inspection to the tour with the second change. Keep the original draft untouched. Limit cleanup to 500 new handwritten production lines across both changes, counting moves, deletions, generated output and tests separately. Reuse the existing session and viewer contracts. When an older interactive session gains authoring, supply its own apps directory without rewriting its saved instructions.
