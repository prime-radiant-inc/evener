import type {
  LaunchConfigLayer,
  LaunchConfigResolved,
  LaunchOption,
  PathValidateResponse,
} from "@evener/appwire-client";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { resetConnectionStoreForTests } from "../../../../stores/connection";
import { resetExtensionsStoreForTests } from "../../../../stores/extensions";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { Toast } from "../../../../widgets";
import { resetToastStoreForTests } from "../../../../widgets/toast/store";
import { toastKinds } from "../../../../widgets/toast/toastTestUtils";
import { LaunchConfigForm } from "./LaunchConfigForm";

afterEach(() => {
  cleanup();
  // handleSubmit's catch pushes an error toast into the module-singleton
  // toast store regardless of whether <Toast/> is mounted; an earlier
  // failed-save test's undisplayed toast otherwise outlives cleanup() and
  // collides with a later test's exact toast list.
  resetToastStoreForTests();
});

function saveStatus(): HTMLElement {
  return screen.getByTestId("launch-config-status");
}

beforeEach(() => {
  vi.useRealTimers();
  resetConnectionStoreForTests();
  resetExtensionsStoreForTests();
});

const OPTIONS: LaunchOption[] = [
  {
    field: "agent",
    wireField: "agent",
    label: "Agent",
    group: "Agent",
    kind: "text",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
  },
  {
    field: "reasoning_effort",
    wireField: "reasoningEffort",
    label: "Reasoning effort",
    group: "Model",
    kind: "select",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
    choices: [
      { value: "", label: "(default)" },
      { value: "high", label: "high" },
    ],
  },
  {
    field: "trace_file",
    wireField: "traceFile",
    label: "Trace file",
    group: "Debug Logging",
    kind: "path",
    pathKind: "outputFile",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
  },
  {
    field: "skills_dirs",
    wireField: "skillsDirs",
    label: "Skill directories",
    group: "Resources",
    kind: "pathList",
    pathKind: "dir",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
  },
  {
    field: "model_fallbacks",
    wireField: "modelFallbacks",
    label: "Model fallbacks",
    group: "Resources",
    kind: "modelList",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
  },
  {
    field: "env",
    wireField: "env",
    label: "Environment variables",
    group: "Environment",
    kind: "envMap",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
  },
  {
    field: "mcps",
    wireField: "mcps",
    label: "MCP servers",
    group: "Resources",
    kind: "mcpServerList",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
  },
  {
    field: "system_prompt_mode",
    wireField: "systemPromptMode",
    label: "System prompt",
    group: "System Prompt",
    kind: "radio",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
    choices: [
      { value: "", label: "Evener default" },
      { value: "file", label: "Pick a file" },
      { value: "inline", label: "Fill in text" },
    ],
  },
  {
    field: "system_prompt_file",
    wireField: "systemPromptFile",
    label: "unused",
    group: "System Prompt",
    kind: "path",
    pathKind: "file",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
  },
  {
    field: "system_prompt_text",
    wireField: "systemPromptText",
    label: "unused",
    group: "System Prompt",
    kind: "multilineText",
    perLaunch: true,
    defaultableLayers: ["global", "project"],
  },
  // Excluded from BOTH pages by defaultableLayers: [] - proves layer
  // filtering happens inside the form, not just by the caller.
  {
    field: "verbose",
    wireField: "verbose",
    label: "Verbose",
    group: "Debug Logging",
    kind: "boolean",
    perLaunch: true,
    defaultableLayers: [],
  },
];

const OK_VALIDATE: (path: string, kind: string) => Promise<PathValidateResponse> = async (path) => ({
  path,
  valid: true,
});

const RESOLVED: LaunchConfigResolved = { effective: {}, layers: {}, provenance: {} };

function renderForm(options: LaunchOption[], current: LaunchConfigLayer = {}) {
  const onSave = vi.fn().mockResolvedValue(RESOLVED);
  const view = render(
    <LaunchConfigForm
      options={options}
      layer="global"
      current={current}
      successToast="Launch defaults saved"
      validatePath={OK_VALIDATE}
      onSave={onSave}
    />,
  );
  return { ...view, onSave };
}

// handleSubmit's own validate -> save chain is all plain promises (no
// timers), so under fake timers the only way to let it fully resolve
// before advancing the clock is draining microtask turns directly -
// waitFor/userEvent's own internal polling is timer-based and would hang
// once vi.useFakeTimers() is active. Mirrors threads.test.ts's own
// flushUntil helper, unconditional turn count since there's no polled
// condition here, only "let everything pending settle".
async function flushMicrotasks(turns = 20): Promise<void> {
  for (let i = 0; i < turns; i++) await Promise.resolve();
}

describe("rendering", () => {
  test("renders every layer-supported option, grouped, in schema order - and excludes an option with no layer support", () => {
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={async () => RESOLVED}
      />,
    );
    // "Agent" is both this schema's group name and its one field's label -
    // both should render (the field via its own FormRow label, the group via
    // the section header), hence getAllByText rather than getByText here.
    expect(screen.getAllByText("Agent").length).toBe(2);
    expect(screen.getByText("Model")).toBeTruthy(); // group header
    expect(screen.getByLabelText("Reasoning effort")).toBeTruthy();
    expect(screen.queryByText("Verbose")).toBeNull(); // defaultableLayers: [] excludes it entirely
  });

  test("folds the 2 prompt-composite leaf fields out of the main loop into their own composite control", () => {
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={async () => RESOLVED}
      />,
    );
    // "unused" labels never render bare - only the composite's own fixed labels do.
    expect(screen.queryByText("unused")).toBeNull();
    expect(screen.getByRole("radiogroup", { name: "System prompt" })).toBeTruthy();
    expect(screen.getByLabelText("System prompt from file")).toBeTruthy();
    expect(screen.getByLabelText("System prompt text")).toBeTruthy();
  });

  test("seeds every field from `current`", () => {
    const current: LaunchConfigLayer = { agent: "custom", skillsDirs: ["/opt/skills"], env: { FOO: "bar" } };
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={current}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={async () => RESOLVED}
      />,
    );
    expect(screen.getByLabelText("Agent")).toHaveProperty("value", "custom");
    expect(screen.getByText("/opt/skills")).toBeTruthy();
    expect(screen.getByText("FOO=bar")).toBeTruthy();
  });

  test("shows a project-layer global-default hint next to a field when globalDefaults supplies one", () => {
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="project"
        current={{}}
        globalDefaults={{ agent: "evener" }}
        successToast="Project launch settings saved"
        validatePath={OK_VALIDATE}
        onSave={async () => RESOLVED}
      />,
    );
    expect(screen.getByText("default: evener")).toBeTruthy();
  });

  test("threads resolvedDefaults down to unset fields, whose empty markers name the inherited value", () => {
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        resolvedDefaults={{ reasoningEffort: "high" }}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={async () => RESOLVED}
      />,
    );
    const select = screen.getByLabelText("Reasoning effort") as HTMLSelectElement;
    expect(Array.from(select.options).map((o) => o.textContent)).toEqual(["high (default)", "high"]);
  });

  test("without resolvedDefaults the empty markers stay plain", () => {
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={async () => RESOLVED}
      />,
    );
    const select = screen.getByLabelText("Reasoning effort") as HTMLSelectElement;
    expect(Array.from(select.options).map((o) => o.textContent)).toEqual(["(default)", "high"]);
  });
});

describe("validation blocks save", () => {
  // The path row is a picker now, so the value gets there by picking a row -
  // and evener/path/validate still gates the save exactly as it did when the
  // same value was typed into a text box.
  test("an invalid path-kind scalar shows an inline error and does not call onSave", async () => {
    const user = userEvent.setup();
    const fake = connectReadyFakeClient();
    fake.on("evener/paths/complete", () => ({ data: ["/tmp/not-real.jsonl"] }));
    const validatePath = vi.fn().mockResolvedValue({ path: "", valid: false, error: "validator-refusal" });
    const onSave = vi.fn().mockResolvedValue(RESOLVED);
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={validatePath}
        onSave={onSave}
      />,
    );
    await user.click(screen.getByLabelText("Trace file"));
    // The panel portals to document.body, so its rows are queried from screen.
    await user.click(await screen.findByRole("option", { name: /not-real\.jsonl/ }));
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await waitFor(() => expect(screen.getByText("validator-refusal")).toBeTruthy());
    expect(validatePath).toHaveBeenCalledWith("/tmp/not-real.jsonl", "output-file");
    expect(onSave).not.toHaveBeenCalled();
  });

  // A launch file may hold a path relative to its project, which the validator
  // cannot judge: it knows only absolute paths.
  test("a stored relative project path the user leaves alone does not block saving another field", async () => {
    const user = userEvent.setup();
    connectReadyFakeClient();
    const validatePath = vi.fn().mockResolvedValue({ path: "", valid: false, error: "validator-refusal" });
    const onSave = vi.fn().mockResolvedValue(RESOLVED);
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="project"
        current={{ traceFile: "out/trace.jsonl" }}
        successToast="Project launch settings saved"
        validatePath={validatePath}
        onSave={onSave}
      />,
    );
    await user.type(screen.getByLabelText("Agent"), "reviewer");
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await waitFor(() =>
      expect(onSave).toHaveBeenCalledWith(expect.objectContaining({ agent: "reviewer", traceFile: "out/trace.jsonl" })),
    );
  });

  test("a stored home-relative project path is still validated", async () => {
    const user = userEvent.setup();
    connectReadyFakeClient();
    const validatePath = vi.fn().mockResolvedValue({ path: "", valid: false, error: "validator-refusal" });
    const onSave = vi.fn().mockResolvedValue(RESOLVED);
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="project"
        current={{ traceFile: "~/trace.jsonl" }}
        successToast="Project launch settings saved"
        validatePath={validatePath}
        onSave={onSave}
      />,
    );
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await waitFor(() => expect(validatePath).toHaveBeenCalledWith("~/trace.jsonl", "output-file"));
    expect(onSave).not.toHaveBeenCalled();
  });

  test("a picked path-kind value reaches onSave once it validates", async () => {
    const user = userEvent.setup();
    const fake = connectReadyFakeClient();
    fake.on("evener/paths/complete", () => ({ data: ["/tmp/trace.jsonl"] }));
    const onSave = vi.fn().mockResolvedValue(RESOLVED);
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={onSave}
      />,
    );
    await user.click(screen.getByLabelText("Trace file"));
    await user.click(await screen.findByRole("option", { name: /trace\.jsonl/ }));
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await waitFor(() =>
      expect(onSave).toHaveBeenCalledWith(expect.objectContaining({ traceFile: "/tmp/trace.jsonl" })),
    );
  });
});

describe("successful save", () => {
  test("collects the form and calls onSave with it", async () => {
    const user = userEvent.setup();
    const onSave = vi.fn().mockResolvedValue(RESOLVED);
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={onSave}
      />,
    );
    await user.type(screen.getByLabelText("Agent"), "custom-agent");
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await waitFor(() => expect(onSave).toHaveBeenCalledWith(expect.objectContaining({ agent: "custom-agent" })));
  });

  test("shows a 'Saved at <time>' status and fires the success toast", async () => {
    const user = userEvent.setup();
    render(
      <>
        <LaunchConfigForm
          options={OPTIONS}
          layer="global"
          current={{}}
          successToast="Launch defaults saved"
          validatePath={OK_VALIDATE}
          onSave={async () => RESOLVED}
        />
        <Toast />
      </>,
    );
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await waitFor(() => expect(saveStatus().getAttribute("data-state")).toBe("saved"));
    expect(toastKinds()).toEqual(["success"]);
  });

  test("calls onSaved with the resolved config the store returned", async () => {
    const user = userEvent.setup();
    const onSaved = vi.fn();
    const resolved: LaunchConfigResolved = {
      effective: {},
      layers: {},
      provenance: {},
      diagnostics: [{ layer: "global", field: "sandbox", message: "hint" }],
    };
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={async () => resolved}
        onSaved={onSaved}
      />,
    );
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await waitFor(() => expect(onSaved).toHaveBeenCalledWith(resolved));
  });
});

describe("failed save", () => {
  test("status shows 'Error: {message}' and fires the failure toast", async () => {
    const user = userEvent.setup();
    render(
      <>
        <LaunchConfigForm
          options={OPTIONS}
          layer="global"
          current={{}}
          successToast="Launch defaults saved"
          validatePath={OK_VALIDATE}
          onSave={async () => {
            throw new Error("disk full");
          }}
        />
        <Toast />
      </>,
    );
    // The polite region is mounted before the failure; the error must land in
    // that same node, because a region created with its content already inside
    // may never be announced.
    const region = saveStatus();
    expect(region.getAttribute("aria-live")).toBe("polite");
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await waitFor(() => expect(saveStatus().getAttribute("data-state")).toBe("error"));
    expect(saveStatus()).toBe(region);
    expect(region.isConnected).toBe(true);
    expect(region.getAttribute("aria-live")).toBe("polite");
    expect(region.textContent).toContain("disk full");
    expect(toastKinds()).toEqual(["error"]);
  });

  test("an env-credential-shaped backend error additionally attaches inline to the env field", async () => {
    const user = userEvent.setup();
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={async () => {
          throw new Error('env key "FOO" looks like a credential; route through evener/auth/apiKey/set');
        }}
      />,
    );
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await waitFor(() => expect(screen.getByText(/looks like a credential/)).toBeTruthy());
  });
});

describe("status self-clear", () => {
  test("a success status self-clears after 5000ms", async () => {
    vi.useFakeTimers();
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={async () => RESOLVED}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await act(() => flushMicrotasks());
    expect(saveStatus().getAttribute("data-state")).toBe("saved");

    act(() => {
      vi.advanceTimersByTime(5001);
    });
    expect(saveStatus().hasAttribute("data-state")).toBe(false);
    expect(saveStatus().textContent).toBe("");
  });

  test("an error status does not self-clear", async () => {
    vi.useFakeTimers();
    render(
      <LaunchConfigForm
        options={OPTIONS}
        layer="global"
        current={{}}
        successToast="Launch defaults saved"
        validatePath={OK_VALIDATE}
        onSave={async () => {
          throw new Error("boom");
        }}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Save launch defaults" }));
    await act(() => flushMicrotasks());
    expect(saveStatus().getAttribute("data-state")).toBe("error");

    act(() => {
      vi.advanceTimersByTime(10000);
    });
    expect(saveStatus().getAttribute("data-state")).toBe("error");
    expect(saveStatus().textContent).toContain("boom");
  });
});

const MODEL_LIST_OPT = OPTIONS.find((option) => option.field === "model_fallbacks")!;

describe("list fields", () => {
  const removeRows: {
    kind: string;
    option: LaunchOption;
    current: LaunchConfigLayer;
    remove: RegExp;
  }[] = [
    {
      kind: "pathList",
      option: OPTIONS.find((option) => option.field === "skills_dirs")!,
      current: { skillsDirs: ["/opt/skills"] },
      remove: /Remove \/opt\/skills/i,
    },
    {
      kind: "envMap",
      option: OPTIONS.find((option) => option.field === "env")!,
      current: { env: { FOO: "bar" } },
      remove: /Remove FOO/i,
    },
    {
      kind: "mcpServerList",
      option: OPTIONS.find((option) => option.field === "mcps")!,
      current: { mcps: [{ name: "myserver", command: "npx", args: ["-y", "server"] }] },
      remove: /Remove myserver/i,
    },
  ];

  test.each(removeRows)("$kind field allows removing entries", async ({ option, current, remove }) => {
    const user = userEvent.setup();
    const { onSave } = renderForm([option], current);
    const removeBtn = screen.getByRole("button", { name: remove });
    await user.click(removeBtn);
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));

    await waitFor(() => expect(onSave).toHaveBeenCalledWith({}));
  });

  test("modelList explicit-empty switch serializes an intentional empty list", async () => {
    const user = userEvent.setup();
    const { onSave } = renderForm([MODEL_LIST_OPT]);

    await user.click(screen.getByRole("switch", { name: "No model fallbacks" }));
    await user.click(screen.getByRole("button", { name: "Save launch defaults" }));

    await waitFor(() => expect(onSave).toHaveBeenCalledWith({ modelFallbacks: [] }));
  });
});
