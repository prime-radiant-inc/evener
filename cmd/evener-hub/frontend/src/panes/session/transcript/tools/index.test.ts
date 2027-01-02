// @vitest-environment jsdom

import { expect, test } from "vitest";
import "./index";
import { defaultToolBody, toolRendererFor } from "../toolRenderers";

// The barrel's import lines are the only reason the running app gets these
// tools' own bodies: a test importing a descriptor module directly stays green
// without them. This file imports only the barrel, and defaultToolBody is what
// a tool with no registration resolves to.
test("importing the barrel registers every tool's own body", () => {
  const registered = [
    "read_file",
    "grep",
    "list_dir",
    "glob",
    "shell",
    "edit_file",
    "write_file",
    "apply_patch",
    "web_fetch",
    "web_search",
    "use_skill",
    "job_status",
    "job_list",
    "job_stop",
    "delegate_send",
    "delegate",
    "ask_user",
    "task_list",
    "read_transcript",
    "read_session_transcript",
    "manage_worktree",
    "find_session_transcripts",
    "run_code",
    "display_html",
    "urls_add",
    "urls_remove",
    "memory_write",
    "memory_edit",
    "memory_read",
    "memory_search",
    "memory_delete",
    "notes_agent_set",
    "notes_read",
    "compact_context",
    "tool_search",
  ];
  for (const name of registered) {
    expect(toolRendererFor(name).body, name).not.toBe(defaultToolBody);
  }
});

// Without its own registration job_watch resolves to the job_* family's
// descriptor, which has a body too.
test("importing the barrel registers job_watch apart from the job family", () => {
  expect(toolRendererFor("job_watch")).not.toBe(toolRendererFor("job_anything_else"));
});

test("an unregistered tool name still falls back to the composed default body (the barrel doesn't break the fallback)", () => {
  expect(toolRendererFor("totally_unregistered_tool_xyz").body).toBe(defaultToolBody);
});
