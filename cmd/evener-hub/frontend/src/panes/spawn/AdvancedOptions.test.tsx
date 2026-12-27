import type { LaunchConfigResolved, LaunchOption } from "@evener/appwire-client";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { expect, test, vi } from "vitest";
import { enterText } from "../../textEntryTestUtils";
import type { ModelCatalog as ModelCatalogEnvelope } from "../../widgets";
import { AdvancedOptions } from "./AdvancedOptions";

function option(partial: Partial<LaunchOption> & { wireField: string; kind: string; label: string }): LaunchOption {
  return { field: partial.wireField, group: "general", perLaunch: true, ...partial };
}

// Every model-valued advanced field renders the shared ModelCatalog picker, so
// the panel needs a catalog loader; this is the smallest real envelope.
const CATALOG: ModelCatalogEnvelope = {
  models: [
    { provider: "openai", model: "gpt-5", displayName: "GPT-5" },
    { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "Claude Sonnet 4.5" },
  ],
  recent: [],
};

const RESOLVED: LaunchConfigResolved = {
  effective: { sandbox: "off", maxRounds: 5 },
  layers: {},
  provenance: {},
};

// Every path-valued field renders the shared PathField browse widget, so the
// panel needs a completion loader; entries are keyed by the listing prefix the
// widget sends, with directory entries carrying a trailing slash the way
// evener/paths/complete's includeFiles mode does. An empty-valued field opens on
// the empty prefix, which the hub resolves to $HOME - here, /opt's contents.
const HOME_ENTRIES = ["/opt/skills/", "/opt/prompt.md"];
const TREE: Record<string, string[]> = {
  "": HOME_ENTRIES,
  "/opt/": HOME_ENTRIES,
};

function renderPanel(
  options: LaunchOption[],
  over: Partial<Parameters<typeof AdvancedOptions>[0]> = {},
  children?: ReactNode,
) {
  const onOverridesChange = over.onOverridesChange ?? vi.fn();
  const validatePath =
    over.validatePath ?? vi.fn(async (path: string) => ({ valid: true, path: path === "~" ? "/opt" : path }));
  const resolveConfig = over.resolveConfig ?? vi.fn().mockResolvedValue(RESOLVED);
  const loadCatalog = over.loadCatalog ?? vi.fn().mockResolvedValue(CATALOG);
  // Mirrors the hub's two modes: a dirs-only response is unsuffixed, and a
  // files-included one keeps the directory slashes.
  const complete =
    over.complete ??
    vi.fn((prefix: string, includeFiles: boolean) => {
      const entries = TREE[prefix] ?? [];
      if (includeFiles) return Promise.resolve(entries);
      return Promise.resolve(entries.filter((e) => e.endsWith("/")).map((e) => e.replace(/\/+$/, "")));
    });
  render(
    <AdvancedOptions
      createDirectory={async () => {}}
      options={options}
      onOverridesChange={onOverridesChange as (o: unknown) => void}
      validatePath={validatePath as (p: string, k: string) => Promise<{ valid: boolean; error?: string }>}
      resolveConfig={resolveConfig as (o: unknown) => Promise<LaunchConfigResolved>}
      loadCatalog={loadCatalog}
      complete={complete}
      values={over.values}
      onValuesChange={over.onValuesChange}
      readValues={over.readValues}
      resolvedDefaults={over.resolvedDefaults}
    >
      {children}
    </AdvancedOptions>,
  );
  return { onOverridesChange, validatePath, resolveConfig, loadCatalog, complete };
}

/** A PathField's closed trigger. A scalar field's trigger is labeled by its
 * FormRow; an add-row picker inside a CollectionEditor has no label, so its
 * name falls back to its own contents (the value plus a "browse" hint). */
function pathTrigger(name: string | RegExp = /browse/i): HTMLElement {
  return screen.getByRole("button", { name });
}

/** The frontend test setup does not load jest-dom. The class check is the
 * sighted-versus-accessibility-only distinction this regression needs: the
 * hidden CollectionEditor label carries its `visuallyHidden` CSS-module class.
 */
function expectSightedText(element: HTMLElement, text: string): void {
  expect(element.textContent).toBe(text);
  expect(element.hidden).toBe(false);
  expect(element.getAttribute("aria-hidden")).not.toBe("true");
  expect(element.className).not.toContain("visuallyHidden");
}

/** Opens a PathField's browse panel and types a literal path into it, which
 * Enter commits (nothing is highlighted, so the typed text IS the answer). The
 * browse panel is portaled to document.body, so it is queried from `screen`. */
async function typePath(user: ReturnType<typeof userEvent.setup>, trigger: HTMLElement, path: string): Promise<void> {
  await user.click(trigger);
  const input = await screen.findByLabelText("Path", { selector: "input" });
  await user.clear(input);
  await enterText(user, input, path);
  await user.type(input, "{Enter}");
  const confirm = screen.queryByRole("button", { name: "Use this folder" });
  if (confirm) {
    await waitFor(() => expect((confirm as HTMLButtonElement).disabled).toBe(false));
    await user.click(confirm);
  }
}

test("is collapsed by default and reveals the panel on toggle", async () => {
  const user = userEvent.setup();
  renderPanel([option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" })]);

  expect(screen.queryByLabelText("Max rounds")).toBeNull();
  await user.click(screen.getByText("Advanced"));
  expect(screen.getByLabelText("Max rounds")).toBeTruthy();
});

test("a boolean control collects true/false and drops the (default)", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "apiLog", kind: "boolean", label: "Log API requests" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Log API requests"), "On");

  expect(onOverridesChange).toHaveBeenLastCalledWith({ apiLog: true });
});

test("a radio control renders with choices", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({
      wireField: "sandbox",
      kind: "radio",
      label: "Sandbox mode",
      choices: [
        { value: "off", label: "Off" },
        { value: "seatbelt", label: "Seatbelt" },
      ],
    }),
  ]);

  await user.click(screen.getByText("Advanced"));
  expect(screen.getByText("Sandbox mode")).toBeTruthy();
  expect(screen.getByText("Off")).toBeTruthy();
  expect(screen.getByText("Seatbelt")).toBeTruthy();

  // Click a radio option
  await user.click(screen.getByText("Seatbelt"));
  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ sandbox: "seatbelt" }));
});

// --- resolved-default labels -------------------------------------------------
//
// The panel receives the effective layer of the pane's own launch/resolve as
// `resolvedDefaults`: a control whose unset state reads "(default)" prepends
// the value a session started now would inherit. Until the resolve lands (no
// prop), the label stays plain "(default)".

test("a boolean control's (default) option names the resolved default (On/Off)", async () => {
  const user = userEvent.setup();
  renderPanel(
    [
      option({ wireField: "apiLog", kind: "boolean", label: "Log API requests" }),
      option({ wireField: "verbose", kind: "boolean", label: "Verbose event log" }),
      option({ wireField: "nonInteractive", kind: "boolean", label: "Non-interactive" }),
    ],
    { resolvedDefaults: { apiLog: true, verbose: false } },
  );

  await user.click(screen.getByText("Advanced"));

  // Each boolean select is [unset, On, Off]; the unset option names the
  // resolved value by carrying that choice's own label.
  const options = (name: string) => Array.from((screen.getByLabelText(name) as HTMLSelectElement).options);
  for (const name of ["Log API requests", "Verbose event log", "Non-interactive"]) {
    expect(
      options(name)
        .map((o) => o.value)
        .slice(1),
    ).toEqual(["true", "false"]);
  }
  const [apiUnset, apiOn] = options("Log API requests");
  expect(apiUnset?.textContent).toContain(apiOn?.textContent);
  const [verboseUnset, verboseOn, verboseOff] = options("Verbose event log");
  expect(verboseUnset?.textContent).toContain(verboseOff?.textContent);
  expect(verboseUnset?.textContent).not.toContain(verboseOn?.textContent);
  // No layer sets this one: the unset option names neither choice.
  const [plainUnset, plainOn, plainOff] = options("Non-interactive");
  expect(plainUnset?.textContent ?? "").not.toBe("");
  expect(plainUnset?.textContent).not.toContain(plainOn?.textContent);
  expect(plainUnset?.textContent).not.toContain(plainOff?.textContent);
});

test("a select control renders exactly one empty option, carrying the resolved default's label", async () => {
  const user = userEvent.setup();
  // reasoning_effort's real schema ships its OWN { value: "", label:
  // "(default)" } choice (schema.go's reasoningChoices): the panel owns the
  // empty option, so the schema's is dropped rather than duplicated.
  renderPanel(
    [
      option({
        wireField: "reasoningEffort",
        kind: "select",
        label: "Reasoning effort",
        choices: [
          { value: "", label: "(default)" },
          { value: "high", label: "high" },
          { value: "max", label: "max" },
        ],
      }),
    ],
    { resolvedDefaults: { reasoningEffort: "high" } },
  );

  await user.click(screen.getByText("Advanced"));

  const select = screen.getByLabelText("Reasoning effort") as HTMLSelectElement;
  expect(select.options[0]?.textContent).toContain("high");
  expect(Array.from(select.options).map((o) => o.value)).toEqual(["", "high", "max"]);
});

test("a select control without a resolved default dedupes the schema's own empty choice to a plain (default)", async () => {
  const user = userEvent.setup();
  renderPanel([
    option({
      wireField: "reasoningEffort",
      kind: "select",
      label: "Reasoning effort",
      choices: [
        { value: "", label: "(default)" },
        { value: "high", label: "high" },
      ],
    }),
  ]);

  await user.click(screen.getByText("Advanced"));

  const select = screen.getByLabelText("Reasoning effort") as HTMLSelectElement;
  expect(Array.from(select.options).map((o) => o.value)).toEqual(["", "high"]);
  expect(select.options[0]?.textContent ?? "").not.toBe("");
  expect(select.options[0]?.textContent).not.toContain("high");
});

test("a select control renders with choices and default option", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({
      wireField: "accessMode",
      kind: "select",
      label: "Access mode",
      choices: [
        { value: "sandboxed", label: "Sandboxed" },
        { value: "workspace", label: "Workspace" },
      ],
    }),
  ]);

  await user.click(screen.getByText("Advanced"));
  const select = screen.getByLabelText("Access mode");
  expect(select).toBeTruthy();

  await user.selectOptions(select, "workspace");
  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ accessMode: "workspace" }));
});

test("a modelPicker control names the resolved default model", async () => {
  const user = userEvent.setup();
  renderPanel([option({ wireField: "fastCheapModel", kind: "modelPicker", label: "Fast cheap model" })], {
    resolvedDefaults: { fastCheapModel: "openai/gpt-5" },
  });

  await user.click(screen.getByText("Advanced"));

  expect(screen.getByRole("button", { name: /change model/i }).textContent).toContain("openai/gpt-5");
});

test("an integer control's placeholder names the resolved default", async () => {
  const user = userEvent.setup();
  renderPanel(
    [
      option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" }),
      option({ wireField: "maxSubagentDepth", kind: "integer", label: "Max subagent depth" }),
    ],
    { resolvedDefaults: { maxRounds: 250, maxSubagentDepth: 2 } },
  );

  await user.click(screen.getByText("Advanced"));

  expect((screen.getByLabelText("Max rounds") as HTMLInputElement).placeholder).toContain("250");
  // A resolved builtin fills the empty control too - the label names it.
  expect((screen.getByLabelText("Max subagent depth") as HTMLInputElement).placeholder).toContain("2");
});

// max_rounds -1 is the flag's unlimited sentinel, and 0 means the same
// (applyDefaults' 0→-1 conversion): both name "unlimited" in words, never the
// raw number.
test.each([-1, 0])("max_rounds %i renders as unlimited in the placeholder, not as a number", async (maxRounds) => {
  const user = userEvent.setup();
  renderPanel([option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" })], {
    resolvedDefaults: { maxRounds },
  });

  await user.click(screen.getByText("Advanced"));

  const placeholder = (screen.getByLabelText("Max rounds") as HTMLInputElement).placeholder;
  expect(placeholder).not.toBe("");
  expect(placeholder).not.toMatch(/\d/);
});

test("a text control's placeholder names the resolved default, clipped when long", async () => {
  const user = userEvent.setup();
  renderPanel(
    [
      option({ wireField: "agent", kind: "text", label: "Agent" }),
      option({ wireField: "systemPromptText", kind: "text", label: "System prompt text" }),
    ],
    { resolvedDefaults: { agent: "evener-canary", systemPromptText: "x".repeat(120) } },
  );

  await user.click(screen.getByText("Advanced"));

  expect((screen.getByLabelText("Agent") as HTMLInputElement).placeholder).toContain("evener-canary");
  // A long free-text default (a system prompt) is clipped, not dumped whole.
  const promptPlaceholder = (screen.getByLabelText("System prompt text") as HTMLInputElement).placeholder;
  expect(promptPlaceholder).toContain("x".repeat(20));
  expect(promptPlaceholder.length).toBeLessThan(80);
});

test("a browsable path control's trigger names the resolved default path", async () => {
  const user = userEvent.setup();
  renderPanel(
    [
      option({ wireField: "traceFile", kind: "path", pathKind: "outputFile", label: "Trace file" }),
      option({ wireField: "cpuProfile", kind: "path", pathKind: "outputFile", label: "CPU profile" }),
    ],
    { resolvedDefaults: { traceFile: "/tmp/demo-trace.log" } },
  );

  await user.click(screen.getByText("Advanced"));

  expect(screen.getByRole("button", { name: /Trace file/i }).textContent).toContain("/tmp/demo-trace.log");
  // No layer sets this one: the trigger names no path.
  const cpuTrigger = screen.getByRole("button", { name: /CPU profile/i });
  expect(cpuTrigger.textContent).not.toBe("");
  expect(cpuTrigger.textContent).not.toContain("demo-trace");
});

// --- inherited collection rows ----------------------------------------------

// The collection list's empty-state row, present only when the list has
// neither local nor inherited entries.
function emptyRow(list: HTMLElement): Element | null {
  return list.querySelector('li [data-reason="empty"]');
}
//
// A collection control's own list holds only the user's per-launch additions;
// entries the effective config would inherit used to be invisible ("None."
// even when a session would pick up several). The panel renders them as
// ghost rows - tagged as inherited, no remove button - computed as the
// resolved effective value minus the user's local entries, which matches each
// kind's merge semantics (pathList/mcps append, env per-key, modelFallbacks
// replace) because resolvedDefaults is the resolve RPC's effective layer and
// already contains the local overrides.

test("a pathList control ghosts inherited entries, and a local add replaces its ghost", async () => {
  const user = userEvent.setup();
  renderPanel([option({ wireField: "skillsDirs", kind: "pathList", pathKind: "dir", label: "Skill directories" })], {
    resolvedDefaults: { skillsDirs: ["/opt/skills"] },
  });

  await user.click(screen.getByText("Advanced"));

  const list = screen.getByRole("list", { name: "Skill directories" });
  expect(emptyRow(list)).toBeNull();
  const ghost = within(list).getByText("/opt/skills").closest("li") as HTMLElement;
  expect(ghost.dataset.kind).toBe("inherited");
  expect(within(ghost).queryByRole("button")).toBeNull();

  // Adding the same path locally turns it into an ordinary removable row and
  // drops the ghost (the effective layer already contains the local entry).
  await typePath(user, pathTrigger(/browse/i), "/opt/skills");
  await user.click(screen.getByRole("button", { name: "Add" }));
  const row = within(list).getByText("/opt/skills").closest("li") as HTMLElement;
  expect(row.dataset.kind).toBe("local");
  expect(within(row).getByRole("button", { name: "Remove /opt/skills" })).toBeTruthy();
  expect(within(list).getAllByRole("listitem")).toHaveLength(1);
});

test("a modelList control ghosts inherited fallbacks", async () => {
  const user = userEvent.setup();
  renderPanel([option({ wireField: "modelFallbacks", kind: "modelList", label: "Model fallbacks" })], {
    resolvedDefaults: { modelFallbacks: ["openai/gpt-5"] },
  });

  await user.click(screen.getByText("Advanced"));

  const list = screen.getByRole("list", { name: "Model fallbacks" });
  const ghost = within(list).getByText("openai/gpt-5").closest("li") as HTMLElement;
  expect(ghost.dataset.kind).toBe("inherited");
  expect(within(ghost).queryByRole("button")).toBeNull();
});

test("an envMap control ghosts inherited entries, and a local override of the same key replaces its ghost", async () => {
  const user = userEvent.setup();
  renderPanel([option({ wireField: "env", kind: "envMap", label: "Env vars" })], {
    resolvedDefaults: { env: { EDITOR: "vim", PAGER: "less" } },
  });

  await user.click(screen.getByText("Advanced"));

  const list = screen.getByRole("list", { name: "Env vars" });
  expect(emptyRow(list)).toBeNull();
  for (const text of ["EDITOR=vim", "PAGER=less"]) {
    const ghost = within(list).getByText(text).closest("li") as HTMLElement;
    expect(ghost.dataset.kind).toBe("inherited");
    expect(within(ghost).queryByRole("button")).toBeNull();
  }

  // Overriding one key locally replaces exactly that ghost row.
  await user.type(screen.getByPlaceholderText("NAME=value"), "EDITOR=emacs{Enter}");
  const row = within(list).getByText("EDITOR=emacs").closest("li") as HTMLElement;
  expect(row.dataset.kind).toBe("local");
  expect(within(row).getByRole("button", { name: "Remove EDITOR" })).toBeTruthy();
  expect(within(list).queryByText("EDITOR=vim")).toBeNull();
  expect(within(list).getByText("PAGER=less")).toBeTruthy();
});

test("an mcpServerList control ghosts inherited servers", async () => {
  const user = userEvent.setup();
  renderPanel([option({ wireField: "mcps", kind: "mcpServerList", label: "MCP servers" })], {
    resolvedDefaults: { mcps: [{ name: "docs", command: "npx", args: ["docs-mcp"] }] },
  });

  await user.click(screen.getByText("Advanced"));

  const list = screen.getByRole("list", { name: "MCP servers" });
  const ghost = within(list).getByText("docs: npx docs-mcp").closest("li") as HTMLElement;
  expect(ghost.dataset.kind).toBe("inherited");
  expect(within(ghost).queryByRole("button")).toBeNull();
});

test("env map control removes an entry", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "env", kind: "envMap", label: "Environment variables" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  // The env control renders inside a collection editor
  // Add an entry first
  const addInput = screen.getByPlaceholderText("NAME=value");
  await user.type(addInput, "FOO=bar{Enter}");

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ env: { FOO: "bar" } }));

  // Remove it
  const removeButton = screen.getByRole("button", { name: /Remove FOO/i });
  await user.click(removeButton);

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({}));
});

test("env map add without equals sign shows error", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "env", kind: "envMap", label: "Environment variables" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  const addInput = screen.getByPlaceholderText("NAME=value");
  await user.type(addInput, "noequals{Enter}");

  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(onOverridesChange).not.toHaveBeenCalled();
});

test("mcp server list renders entries with name and command", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "mcpServers", kind: "mcpServerList", label: "MCP servers" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  const addInput = screen.getByPlaceholderText("name=command arg1 arg2");
  await user.type(addInput, "myserver=npx -y server{Enter}");

  await waitFor(() =>
    expect(onOverridesChange).toHaveBeenLastCalledWith({
      mcpServers: [{ name: "myserver", command: "npx", args: ["-y", "server"] }],
    }),
  );
});

test("mcp server list removes an entry", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "mcpServers", kind: "mcpServerList", label: "MCP servers" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  const addInput = screen.getByPlaceholderText("name=command arg1 arg2");
  await user.type(addInput, "myserver=npx -y server{Enter}");

  await waitFor(() => expect(screen.getByText(/myserver: npx -y server/i)).toBeTruthy());
  const removeButton = screen.getByRole("button", { name: /Remove myserver/i });
  await user.click(removeButton);

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({}));
});

test("mcp add without equals sign shows error", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "mcpServers", kind: "mcpServerList", label: "MCP servers" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  const addInput = screen.getByPlaceholderText("name=command arg1 arg2");
  await user.type(addInput, "noequals{Enter}");

  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(onOverridesChange).not.toHaveBeenCalled();
});

test("mcp add with empty command shows error", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "mcpServers", kind: "mcpServerList", label: "MCP servers" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  const addInput = screen.getByPlaceholderText("name=command arg1 arg2");
  await user.type(addInput, "myserver={Enter}");

  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(onOverridesChange).not.toHaveBeenCalled();
});

test("mcp add with duplicate name shows error", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "mcpServers", kind: "mcpServerList", label: "MCP servers" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  const addInput = screen.getByPlaceholderText("name=command arg1 arg2");
  await user.type(addInput, "myserver=npx -y server{Enter}");
  await waitFor(() => expect(screen.getByText(/myserver: npx -y server/i)).toBeTruthy());

  // Add same name again
  await user.type(addInput, "myserver=other-command{Enter}");
  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(onOverridesChange).toHaveBeenCalledTimes(1);
  expect(onOverridesChange).toHaveBeenLastCalledWith({
    mcpServers: [{ name: "myserver", command: "npx", args: ["-y", "server"] }],
  });
});

test.each([
  {
    outcome: "an env entry without an equals sign is refused",
    option: option({ wireField: "env", kind: "envMap", label: "Environment variables" }),
    placeholder: "NAME=value",
    preceding: "",
    precedingText: null,
    rejected: "noequals",
    accepted: [],
  },
  {
    outcome: "an MCP entry without an equals sign is refused",
    option: option({ wireField: "mcpServers", kind: "mcpServerList", label: "MCP servers" }),
    placeholder: "name=command arg1 arg2",
    preceding: "",
    precedingText: null,
    rejected: "noequals",
    accepted: [],
  },
  {
    outcome: "an MCP entry with an empty command is refused",
    option: option({ wireField: "mcpServers", kind: "mcpServerList", label: "MCP servers" }),
    placeholder: "name=command arg1 arg2",
    preceding: "",
    precedingText: null,
    rejected: "myserver=",
    accepted: [],
  },
  {
    outcome: "a duplicate MCP server name is refused",
    option: option({ wireField: "mcpServers", kind: "mcpServerList", label: "MCP servers" }),
    placeholder: "name=command arg1 arg2",
    preceding: "myserver=npx -y server",
    precedingText: /myserver: npx -y server/i,
    rejected: "myserver=other-command",
    accepted: [{ mcpServers: [{ name: "myserver", command: "npx", args: ["-y", "server"] }] }],
  },
])("$outcome", async ({ option: fieldOption, placeholder, preceding, precedingText, rejected, accepted }) => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([fieldOption]);

  await user.click(screen.getByText("Advanced"));
  const addInput = screen.getByPlaceholderText(placeholder);
  if (preceding) {
    await user.type(addInput, `${preceding}{Enter}`);
    await waitFor(() => expect(screen.getByText(precedingText as RegExp)).toBeTruthy());
  }
  await user.type(addInput, `${rejected}{Enter}`);

  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(onOverridesChange).toHaveBeenCalledTimes(accepted.length);
  accepted.forEach((call, index) => {
    expect(onOverridesChange).toHaveBeenNthCalledWith(index + 1, call);
  });
});

test("model list control removes an entry", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "modelFallbacks", kind: "modelList", label: "Model fallbacks" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  // Add a model
  await user.click(screen.getByRole("button", { name: /change model/i }));
  await user.click(await screen.findByText("Claude Sonnet 4.5"));
  await user.click(screen.getByRole("button", { name: "Add" }));

  await waitFor(() => expect(screen.getByText("anthropic/claude-sonnet-4-5")).toBeTruthy());

  // Remove it
  const removeButton = screen.getByRole("button", { name: /Remove anthropic\/claude-sonnet-4-5/i });
  await user.click(removeButton);

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({}));
});

test("an integer control collects a parsed number", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" })]);

  await user.click(screen.getByText("Advanced"));
  await user.type(screen.getByLabelText("Max rounds"), "7");

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ maxRounds: 7 }));
});

test("a failing path validation flags the field invalid so it is dropped from the overrides", async () => {
  const user = userEvent.setup();
  const validatePath = vi.fn().mockResolvedValue({ valid: false, error: "path is a directory" });
  const { onOverridesChange } = renderPanel(
    [option({ wireField: "systemPromptFile", kind: "path", label: "System prompt file", pathKind: "file" })],
    { validatePath },
  );

  await user.click(screen.getByText("Advanced"));
  await typePath(user, pathTrigger(/^System prompt file:/), "/etc");

  expect(await screen.findByText("path is a directory")).toBeTruthy();
  await waitFor(() => expect(validatePath).toHaveBeenCalledWith("/etc", "file"));
  // Collected overrides must not include the invalid field.
  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({}));
});

test("a failing path validator clears the error (fail-open)", async () => {
  const user = userEvent.setup();
  const validatePath = vi.fn((path: string) =>
    path === "/invalid/path"
      ? Promise.resolve({ valid: false, error: "path is invalid" })
      : Promise.reject(new Error("network error")),
  );
  const { onOverridesChange } = renderPanel(
    [option({ wireField: "traceFile", kind: "path", label: "Trace file", pathKind: "file" })],
    { validatePath },
  );

  await user.click(screen.getByText("Advanced"));
  await user.click(screen.getByRole("button", { name: /Trace file/i }));
  await screen.findByRole("combobox", { name: "Path" });
  await user.keyboard("/invalid/path{Enter}");
  expect(await screen.findByText("path is invalid")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: /Trace file/i }));
  await screen.findByRole("combobox", { name: "Path" });
  await user.keyboard("/unverifiable/path{Enter}");

  await waitFor(() => expect(screen.queryByText("path is invalid")).toBeNull());
  expect(validatePath).toHaveBeenLastCalledWith("/unverifiable/path", "file");
  expect(onOverridesChange).toHaveBeenLastCalledWith({ traceFile: "/unverifiable/path" });
});

test("a path field with empty value clears the error", async () => {
  const user = userEvent.setup();
  const validatePath = vi.fn().mockResolvedValue({ valid: false, error: "path is invalid" });
  const { onOverridesChange } = renderPanel(
    [option({ wireField: "traceFile", kind: "path", label: "Trace file", pathKind: "file" })],
    { validatePath },
  );

  await user.click(screen.getByText("Advanced"));
  await user.click(screen.getByRole("button", { name: /Trace file/i }));
  await screen.findByRole("combobox", { name: "Path" });
  await user.keyboard("/invalid/path{Enter}");
  expect(await screen.findByText("path is invalid")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: /Trace file/i }));
  await screen.findByRole("combobox", { name: "Path" });
  await user.keyboard("{Backspace}{Enter}");

  await waitFor(() => expect(screen.queryByText("path is invalid")).toBeNull());
  expect(validatePath).toHaveBeenLastCalledWith("/invalid/path", "file");
  expect(onOverridesChange).toHaveBeenLastCalledWith({});
});

// evener/path/validate spells the output-file kind "output-file"; the schema
// spells it "outputFile". Sending the schema spelling falls through the RPC's
// switch to a plain stat, which rejects the not-yet-existing file an
// outputFile field exists to name (spec 3.4).
test.each([
  ["file", "file"],
  ["dir", "dir"],
  ["outputFile", "output-file"],
])("a %s-kind path field validates with the RPC's own kind %s", async (pathKind, wireKind) => {
  const user = userEvent.setup();
  const { validatePath } = renderPanel([
    option({ wireField: "traceFile", kind: "path", label: "Trace file", pathKind }),
  ]);

  await user.click(screen.getByText("Advanced"));
  await typePath(user, pathTrigger(/^Trace file:/), "/opt/new.log");

  await waitFor(() => expect(validatePath).toHaveBeenCalledWith("/opt/new.log", wireKind));
});

test("show resolved config previews the effective launch config", async () => {
  const user = userEvent.setup();
  renderPanel([option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" })]);

  await user.click(screen.getByText("Advanced"));
  await user.click(screen.getByRole("button", { name: "Show resolved config" }));

  const pre = await screen.findByLabelText("Resolved config");
  expect(pre.textContent).toContain('"sandbox": "off"');
  expect(pre.textContent).toContain('"maxRounds": 5');
  expect(within(pre).getByRole("button", { name: "Copy" })).toBeTruthy();
});

test("show resolved config shows error when resolveConfig fails", async () => {
  const user = userEvent.setup();
  const resolveConfig = vi.fn().mockRejectedValue(new Error("resolve failed"));
  renderPanel([option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" })], { resolveConfig });

  await user.click(screen.getByText("Advanced"));
  await user.click(screen.getByRole("button", { name: "Show resolved config" }));

  await waitFor(() => {
    expect(screen.getByRole("alert").textContent).toContain("resolve failed");
  });
});

test("show resolved config shows error with non-Error throw", async () => {
  const user = userEvent.setup();
  const resolveConfig = vi.fn().mockRejectedValue("string error");
  renderPanel([option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" })], { resolveConfig });

  await user.click(screen.getByText("Advanced"));
  await user.click(screen.getByRole("button", { name: "Show resolved config" }));

  await waitFor(() => {
    expect(screen.getByRole("alert").textContent).toContain("string error");
  });
});

test.each([
  { outcome: "an Error rejection shows its message", failure: new Error("resolve failed"), shown: "resolve failed" },
  { outcome: "a non-Error rejection shows its value", failure: "string error", shown: "string error" },
])("show resolved config reports $outcome", async ({ failure, shown }) => {
  const user = userEvent.setup();
  const resolveConfig = vi.fn().mockRejectedValue(failure);
  renderPanel([option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" })], { resolveConfig });

  await user.click(screen.getByText("Advanced"));
  await user.click(screen.getByRole("button", { name: "Show resolved config" }));

  await waitFor(() => {
    expect(screen.getByRole("alert").textContent).toContain(shown);
  });
});

test("renders children inside the expanded panel, before any schema control (9ct0)", async () => {
  const user = userEvent.setup();
  renderPanel(
    [option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" })],
    {},
    <div data-testid="child-slot">hi</div>,
  );

  expect(screen.queryByTestId("child-slot")).toBeNull(); // panel is collapsed by default
  await user.click(screen.getByText("Advanced"));

  // The child slot opens inside the disclosure, as the panel's first child,
  // ahead of the schema controls.
  const disclosure = screen.getByTestId("spawn-advanced-options") as HTMLDetailsElement;
  expect(disclosure.open).toBe(true);
  const slot = within(disclosure).getByTestId("child-slot");
  expect(slot.parentElement?.firstElementChild).toBe(slot);
  expect(
    slot.compareDocumentPosition(within(disclosure).getByLabelText("Max rounds")) & Node.DOCUMENT_POSITION_FOLLOWING,
  ).toBeTruthy();
});

// --- model-valued fields all use the shared searchable picker ---------------

test("a modelPicker field renders the shared model picker, not a free-text box", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "fastCheapModel", kind: "modelPicker", label: "Fast cheap model" }),
  ]);

  await user.click(screen.getByText("Advanced"));

  expect(screen.getByText("Fast cheap model")).toBeTruthy();
  expect(screen.queryByRole("textbox")).toBeNull();
  await user.click(screen.getByRole("button", { name: /change model/i }));
  await user.click(await screen.findByText("GPT-5"));

  await waitFor(() => expect(onOverridesChange).toHaveBeenCalledWith({ fastCheapModel: "openai/gpt-5" }));
});

test("a modelList field adds from the picker instead of a hand-typed provider/model", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "modelFallbacks", kind: "modelList", label: "Model fallbacks" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  await user.click(screen.getByRole("button", { name: /change model/i }));
  await user.click(await screen.findByText("Claude Sonnet 4.5"));
  await user.click(screen.getByRole("button", { name: "Add" }));

  await waitFor(() =>
    expect(onOverridesChange).toHaveBeenCalledWith({ modelFallbacks: ["anthropic/claude-sonnet-4-5"] }),
  );
});

test.each([
  ["pathList", "Skill directories", "Directories containing skills."],
  ["modelList", "Model fallbacks", undefined],
  ["envMap", "Environment variables", undefined],
  ["mcpServerList", "MCP servers", undefined],
])("a %s collection renders its visible schema label and help", async (kind, label, description) => {
  const user = userEvent.setup();
  renderPanel([option({ wireField: kind, kind, label, description })]);

  await user.click(screen.getByText("Advanced"));

  const section = screen.getByRole("group", { name: label });
  const labelId = section.getAttribute("aria-labelledby");
  if (!labelId) throw new Error("expected the collection section to reference its visible schema label");
  const visibleLabel = document.getElementById(labelId);
  if (!visibleLabel) throw new Error("expected the visible schema label to be in the document");
  expectSightedText(visibleLabel, label);
  const helpId = section.getAttribute("aria-describedby");
  if (description) {
    const help = document.getElementById(helpId ?? "");
    if (!help) throw new Error("expected the collection section to be described by its visible help");
    expectSightedText(help, description);
  } else {
    expect(helpId).toBeNull();
  }
});

test("a modelList field rejects a model already in the list", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "modelFallbacks", kind: "modelList", label: "Model fallbacks" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  async function addSonnet() {
    await user.click(screen.getByRole("button", { name: /change model/i }));
    await user.click(await screen.findByText("Claude Sonnet 4.5"));
    await user.click(screen.getByRole("button", { name: "Add" }));
  }
  await addSonnet();
  await waitFor(() => expect(onOverridesChange).toHaveBeenCalled());
  vi.mocked(onOverridesChange as (o: unknown) => void).mockClear();
  await addSonnet();

  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(onOverridesChange).not.toHaveBeenCalled();
});

// --- path-valued fields all browse, rather than being typed blind -----------

test("a path field renders the browse widget and collects the picked path", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "systemPromptFile", kind: "path", label: "System prompt file", pathKind: "file" }),
  ]);

  await user.click(screen.getByText("Advanced"));

  // The field is the browse trigger, not a text box to type a path into blind.
  expect(screen.queryByRole("textbox")).toBeNull();
  await user.click(pathTrigger(/^System prompt file:/));
  await user.click(await screen.findByText("prompt.md"));

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ systemPromptFile: "/opt/prompt.md" }));
});

// The schema's pathKind is what decides whether the listing includes files, so
// it has to reach the widget: an outputFile field names a file (includeFiles
// true, so existing files are pickable references) while a dir field never
// lists one.
test.each([
  ["file", true],
  ["outputFile", true],
  ["dir", false],
])("a %s-kind path field asks for includeFiles=%s", async (pathKind, includeFiles) => {
  const user = userEvent.setup();
  const { complete } = renderPanel([option({ wireField: "somePath", kind: "path", label: "Some path", pathKind })]);

  await user.click(screen.getByText("Advanced"));
  await user.click(pathTrigger(/^Some path:/));

  await waitFor(() => expect(complete).toHaveBeenCalledWith(expect.any(String), includeFiles));
});

test("a command-kind path option stays a plain text input, since a command is not browsable", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "agent", kind: "path", label: "Agent", pathKind: "command" }),
  ]);

  await user.click(screen.getByText("Advanced"));

  expect(screen.getByLabelText("Agent").tagName).toBe("INPUT");
  await user.type(screen.getByLabelText("Agent"), "evener");

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ agent: "evener" }));
});

/** Directory selection fills the draft; Add submits that confirmed path. */
async function browseAndAdd(user: ReturnType<typeof userEvent.setup>, rowName: string): Promise<void> {
  await user.click(pathTrigger());
  await user.click(await screen.findByText(rowName));
  await user.click(screen.getByRole("button", { name: "Use this folder" }));
  await user.click(screen.getByRole("button", { name: "Add" }));
}

test("a pathList field adds from the browse widget instead of a hand-typed path", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "skillsDirs", kind: "pathList", label: "Skill directories", pathKind: "dir" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  await browseAndAdd(user, "skills");

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ skillsDirs: ["/opt/skills"] }));
});

test("a pathList field also accepts a path typed into the browse panel", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "skillsDirs", kind: "pathList", label: "Skill directories", pathKind: "dir" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  await typePath(user, pathTrigger(), "/elsewhere/skills");
  await user.click(screen.getByRole("button", { name: "Add" }));

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ skillsDirs: ["/elsewhere/skills"] }));
});

// All three real pathList options are perLaunch, so they render together in one
// panel. CollectionEditor renders no label of its own in renderAddField mode, so
// without the option's label on the picker all three add triggers are named by
// the same text and nothing on the page tells them apart.
test("each pathList add picker is named by its own option", async () => {
  const user = userEvent.setup();
  renderPanel([
    option({ wireField: "skillsDirs", kind: "pathList", label: "Skill directories", pathKind: "dir" }),
    option({ wireField: "pluginDirs", kind: "pathList", label: "Plugin directories", pathKind: "dir" }),
    option({ wireField: "mcpConfigs", kind: "pathList", label: "MCP config files", pathKind: "file" }),
  ]);

  await user.click(screen.getByText("Advanced"));

  for (const label of ["Skill directories", "Plugin directories", "MCP config files"]) {
    expect(screen.getByRole("button", { name: new RegExp(`^${label}:`) })).toBeTruthy();
  }
});

// A pathList add reaches the daemon on the same wire field a Settings add does,
// so it is gated the same way: evener/path/validate runs on the add itself. The
// assertion is on the validate CALL, not on the add's side effect - an
// unvalidated add produces the same override, so only the RPC distinguishes
// them.
test("a pathList add is validated server-side with the option's own kind", async () => {
  const user = userEvent.setup();
  const { validatePath, onOverridesChange } = renderPanel([
    option({ wireField: "skillsDirs", kind: "pathList", label: "Skill directories", pathKind: "dir" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  await browseAndAdd(user, "skills");

  await waitFor(() => expect(validatePath).toHaveBeenCalledWith("/opt/skills", "dir"));
  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ skillsDirs: ["/opt/skills"] }));
});

// The mcpConfigs list holds files, and the kind sent has to be the RPC's own
// spelling - schemaPathKind owns that mapping for both surfaces.
test.each([
  ["file", "file"],
  ["outputFile", "output-file"],
])("a %s-kind pathList add validates with the RPC's own kind %s", async (pathKind, wireKind) => {
  const user = userEvent.setup();
  const { validatePath } = renderPanel([
    option({ wireField: "mcpConfigs", kind: "pathList", label: "MCP config files", pathKind }),
  ]);

  await user.click(screen.getByText("Advanced"));
  await typePath(user, pathTrigger(), "/tmp/mcp.json");
  await user.click(screen.getByRole("button", { name: "Add" }));

  await waitFor(() => expect(validatePath).toHaveBeenCalledWith("/tmp/mcp.json", wireKind));
});

test("a pathList add the server rejects shows an inline error and is not collected", async () => {
  const user = userEvent.setup();
  const validatePath = vi.fn(
    async (path: string): Promise<{ valid: boolean; path: string; error?: string }> => ({ valid: true, path }),
  );
  const { onOverridesChange } = renderPanel(
    [option({ wireField: "skillsDirs", kind: "pathList", label: "Skill directories", pathKind: "dir" })],
    { validatePath },
  );

  await user.click(screen.getByText("Advanced"));
  await typePath(user, pathTrigger(), "/nope");
  validatePath.mockResolvedValue({ valid: false, path: "/nope", error: "path does not exist" });
  await user.click(screen.getByRole("button", { name: "Add" }));

  expect(await screen.findByText("path does not exist")).toBeTruthy();
  expect(onOverridesChange).not.toHaveBeenCalledWith({ skillsDirs: ["/nope"] });
});

test("a pathList add stores the server-canonicalized path", async () => {
  const user = userEvent.setup();
  const validatePath = vi.fn().mockResolvedValue({ valid: true, path: "/opt/skills" });
  const { onOverridesChange } = renderPanel(
    [option({ wireField: "skillsDirs", kind: "pathList", label: "Skill directories", pathKind: "dir" })],
    { validatePath },
  );

  await user.click(screen.getByText("Advanced"));
  await typePath(user, pathTrigger(), "/opt/../opt/skills");
  await user.click(screen.getByRole("button", { name: "Add" }));

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ skillsDirs: ["/opt/skills"] }));
});

test("a pathList add is not blocked when the validate RPC itself fails", async () => {
  const user = userEvent.setup();
  const validatePath = vi.fn(async (path: string) => ({ valid: true, path: path === "~" ? "/opt" : path }));
  const { onOverridesChange } = renderPanel(
    [option({ wireField: "skillsDirs", kind: "pathList", label: "Skill directories", pathKind: "dir" })],
    { validatePath },
  );

  await user.click(screen.getByText("Advanced"));
  await typePath(user, pathTrigger(), "/opt/skills");
  validatePath.mockRejectedValue(new Error("socket closed"));
  await user.click(screen.getByRole("button", { name: "Add" }));

  await waitFor(() => expect(onOverridesChange).toHaveBeenLastCalledWith({ skillsDirs: ["/opt/skills"] }));
});

test("a pathList field rejects a path already in the list", async () => {
  const user = userEvent.setup();
  const { onOverridesChange } = renderPanel([
    option({ wireField: "skillsDirs", kind: "pathList", label: "Skill directories", pathKind: "dir" }),
  ]);

  await user.click(screen.getByText("Advanced"));
  await browseAndAdd(user, "skills");
  await waitFor(() => expect(onOverridesChange).toHaveBeenCalled());
  vi.mocked(onOverridesChange as (o: unknown) => void).mockClear();
  await browseAndAdd(user, "skills");

  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(onOverridesChange).not.toHaveBeenCalled();
});

// RoboRev PR1131 finding 6: showResolved resolved collectAdvancedOverrides from
// the render snapshot (`values`) instead of currentValues(), so an edit merged
// into the draft by a just-settled async validation is missing from the preview.
// Here readValues is the live draft reader and values is the stale render
// snapshot: the preview must reflect the live value.
test("show resolved config resolves from the live draft values, not the render snapshot", async () => {
  const user = userEvent.setup();
  const resolveConfig = vi.fn().mockResolvedValue(RESOLVED);
  renderPanel([option({ wireField: "maxRounds", kind: "integer", label: "Max rounds" })], {
    values: { maxRounds: { value: "1" } },
    readValues: () => ({ maxRounds: { value: "2" } }),
    resolveConfig,
  });

  await user.click(screen.getByText("Advanced"));
  await user.click(screen.getByRole("button", { name: "Show resolved config" }));

  await waitFor(() => expect(resolveConfig).toHaveBeenCalled());
  expect(resolveConfig).toHaveBeenCalledWith({ maxRounds: 2 });
});
