import type {
  HarnessConfigOption,
  HarnessOptionsResponse,
  ThreadStartParams,
  ThreadStartResponse,
} from "@evener/appwire-client";
import { ClientNotReadyError, RequestTimeoutError, WireError } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { toastKinds, toastReasons } from "../../widgets/toast/toastTestUtils";
import { insertEditorTextAt, selectEditorText } from "../session/testing/editor";
import { installImageDecode } from "../session/testing/imageEncoding";
import { SPAWN_DEFAULTS_PREFIX } from "./spawnDefaults";
import { selectSpawnDirectory } from "./spawnDrafts";
import {
  accessRowTrigger,
  chooseHost,
  effortControl,
  effortOptionValues,
  effortSelect,
  expectWorkingDir,
  fillPrompt,
  installCanvasStubs,
  installSpawnTestHooks,
  modelListRequests,
  modelTrigger,
  modelValue,
  openDesktopPluginSelection,
  openWorkingDir,
  pastePngInto,
  pickModel,
  promptField,
  readyClient,
  renderSpawn,
  SPAWN_PLUGIN_PREVIEW,
  scriptModelList,
  seedSources,
  settled,
  setupUser,
  setWorkingDir,
  startResponse,
  visitSpawnURL,
} from "./spawnTestUtils";

installSpawnTestHooks();

const ACP_CONFIG_OPTIONS: HarnessConfigOption[] = [
  {
    id: "model",
    label: "Model",
    category: "model",
    currentValue: "default",
    values: [
      { value: "default", label: "Default" },
      { value: "opus", label: "Opus" },
    ],
  },
  {
    id: "effort",
    label: "Effort",
    category: "thought_level",
    currentValue: "low",
    values: [
      { value: "low", label: "Low" },
      { value: "high", label: "High" },
    ],
  },
];

function stageFile(name = "notes.pdf"): void {
  const input = document.querySelector('input[type="file"]') as HTMLInputElement;
  fireEvent.change(input, {
    target: { files: [new File([new Uint8Array([1, 2, 3])], name, { type: "application/pdf" })] },
  });
}

function pasteClipboard(el: HTMLElement, text: string, files: File[]): void {
  const event = new Event("paste", { bubbles: true, cancelable: true });
  Object.defineProperty(event, "clipboardData", {
    value: {
      items: files.map((file) => ({ kind: "file", type: file.type, getAsFile: () => file })),
      files,
      types: ["Files", "text/plain"],
      getData: (type: string) => (type === "text/plain" ? text : ""),
    },
  });
  el.dispatchEvent(event);
}

// Files are opt-in: a controller that never advertised file input holds Start,
// keeps the staged file, and says why - the chord included.
test("a staged file holds Start when the controller does not advertise file input", async () => {
  const fake = readyClient((f) => {
    const initialize = f.initializeResult;
    if (initialize !== null) {
      f.scriptHandshake({ ...initialize, features: { ...initialize.features, fileInput: false } });
    }
  });
  renderSpawn(fake);
  await settled();
  stageFile();
  await screen.findByTestId("spawn-file-unsupported");
  expect(screen.getByTestId("spawn-attachments")).toBeTruthy();
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(true);
  fireEvent.keyDown(promptField(), { key: "Enter", ctrlKey: true });
  await settled();
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});

test("a staged file holds Start when the selected harness does not take files", async () => {
  const fake = readyClient((f) => {
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", label: "evener", kind: "evener" }],
    }));
  });
  renderSpawn(fake);
  await settled();
  stageFile();
  await screen.findByTestId("spawn-file-unsupported");
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(true);
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});

test("choosing an ACP harness keeps a staged image removable and starts with text only", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const cwd = "/tmp/review";
  const draft = selectSpawnDirectory(cwd);
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    })),
  );
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();
  await act(async () => pastePngInto(promptField(), "notes.png"));
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  expect(draft.fields.getState().harness).toBe(acp.id);
  expect(screen.queryByTestId("spawn-model-trigger")).toBeNull();
  expect(screen.queryByTestId("spawn-attach")).toBeNull();
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(true);
  fireEvent.keyDown(promptField(), { key: "Enter", ctrlKey: true });
  await settled();
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
  await user.click(screen.getByRole("button", { name: "Remove notes.png" }));
  await fillPrompt(user, "review");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() =>
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toEqual({
      cwd,
      harness: acp.id,
      input: [{ type: "text", text: "review" }],
    }),
  );
});

test("a file drop still stages on the native Evener harness", async () => {
  const fake = readyClient();
  renderSpawn(fake);
  await settled();
  const file = new File([new Uint8Array([1, 2, 3])], "dropped.pdf", { type: "application/pdf" });
  fireEvent.drop(promptField(), { dataTransfer: { files: [file] } });
  await screen.findByTestId("spawn-attachments");
  expect(screen.getByRole("button", { name: "Remove dropped.pdf" })).toBeTruthy();
});

test("a text-only ACP harness refuses new pasted and dropped files while a staged attachment stays removable", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const cwd = "/tmp/review";
  const draft = selectSpawnDirectory(cwd);
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener", fileInput: true }, acp],
    })),
  );
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();

  // A file staged before the harness switch stays in the draft and removable.
  await act(async () => pastePngInto(promptField(), "staged.png"));
  await screen.findByRole("button", { name: "View staged.png" });
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);

  await act(async () => pastePngInto(promptField(), "pasted.png"));
  expect(screen.queryByRole("button", { name: "View pasted.png" })).toBeNull();

  const dropped = new File([new Uint8Array([1, 2, 3])], "dropped.pdf", { type: "application/pdf" });
  fireEvent.drop(promptField(), { dataTransfer: { files: [dropped] } });
  await settled();
  expect(screen.queryByRole("button", { name: "Remove dropped.pdf" })).toBeNull();
  expect(draft.attachments.getState().items.map((item) => item.name)).toEqual(["staged.png"]);

  await user.click(screen.getByRole("button", { name: "Remove staged.png" }));
  expect(screen.queryByRole("button", { name: "View staged.png" })).toBeNull();
  expect(draft.attachments.getState().items).toEqual([]);
});

test("mixed text and file clipboard contents keep the pasted text under a text-only ACP harness", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const cwd = "/tmp/review";
  const draft = selectSpawnDirectory(cwd);
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener", fileInput: true }, acp],
    })),
  );
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);

  const file = new File([new Uint8Array([1])], "mixed.pdf", { type: "application/pdf" });
  act(() => {
    pasteClipboard(promptField(), "pasted prose", [file]);
  });
  await settled();
  expect(promptField().textContent).toBe("pasted prose");
  expect(draft.attachments.getState().items).toEqual([]);
  expect(screen.queryByTestId("spawn-attachments")).toBeNull();
});

test("a remembered access restriction holds Start on an ACP harness until cleared", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const cwd = "/tmp/review";
  const draft = selectSpawnDirectory(cwd);
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    })),
  );
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();
  // The draft remembers a confinement chosen under the native harness.
  await user.click(accessRowTrigger());
  await user.selectOptions(screen.getByLabelText("Access mode"), "restricted");
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  expect(draft.fields.getState().harness).toBe(acp.id);
  // The remembered choice stays visible and named instead of being dropped.
  expect(screen.getByTestId("spawn-effective-access").getAttribute("hidden")).toBeNull();
  await fillPrompt(user, "review");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(toastKinds()).toContain("error"));
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
  // Clearing the remembered choice releases the start (the row stayed open).
  await user.selectOptions(screen.getByLabelText("Access mode"), "");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() =>
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toEqual({
      cwd,
      harness: acp.id,
      input: [{ type: "text", text: "review" }],
    }),
  );
});

test("clearing the Access choice releases an Advanced-override confinement", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const cwd = "/tmp/review";
  const draft = selectSpawnDirectory(cwd);
  draft.fields.setState({ advancedOverrides: { sandbox: "read-only" } });
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) => {
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    }));
    // The host's schema must offer the sandbox field, or the native phase
    // strips the remembered override before the harness ever switches.
    f.on("evener/launch/schema", () => ({
      options: [
        {
          field: "sandbox",
          wireField: "sandbox",
          label: "Sandbox",
          group: "sandbox",
          kind: "select",
          perLaunch: true,
          choices: ["", "off", "read-only", "workspace-write", "restricted"].map((value) => ({
            value,
            label: value,
          })),
        },
      ],
    }));
  });
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  expect(draft.fields.getState().harness).toBe(acp.id);
  // The remembered Advanced choice stays visible and holds Start.
  expect(screen.getByTestId("spawn-effective-access").getAttribute("hidden")).toBeNull();
  await fillPrompt(user, "review");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(toastKinds()).toContain("error"));
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
  // The default option is the way out: it clears the Access choice and the
  // Advanced override together, since the ACP panel cannot reach the latter.
  await user.click(accessRowTrigger());
  await user.selectOptions(screen.getByLabelText("Access mode"), "");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() =>
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toEqual({
      cwd,
      harness: acp.id,
      input: [{ type: "text", text: "review" }],
    }),
  );
  expect(draft.fields.getState().advancedOverrides.sandbox).toBeUndefined();
});

test("the held ACP row clears an Advanced-only restriction with an explicit action", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const cwd = "/tmp/review";
  const draft = selectSpawnDirectory(cwd);
  draft.fields.setState({ advancedOverrides: { sandbox: "read-only" } });
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) => {
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    }));
    // The host's schema must offer the sandbox field, or the native phase
    // strips the remembered override before the harness ever switches.
    f.on("evener/launch/schema", () => ({
      options: [
        {
          field: "sandbox",
          wireField: "sandbox",
          label: "Sandbox",
          group: "sandbox",
          kind: "select",
          perLaunch: true,
          choices: ["", "off", "read-only", "workspace-write", "restricted"].map((value) => ({
            value,
            label: value,
          })),
        },
      ],
    }));
  });
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  await fillPrompt(user, "review");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(toastKinds()).toContain("error"));
  // Access sits at its default and the restriction lives only in the
  // Advanced override: a browser select at its default fires no change
  // event for its own value picked again, so the held row carries an
  // explicit clear that releases the hold without the select.
  await user.click(accessRowTrigger());
  await user.click(await screen.findByTestId("spawn-access-clear"));
  expect(draft.fields.getState().advancedOverrides.sandbox).toBeUndefined();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() =>
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toEqual({
      cwd,
      harness: acp.id,
      input: [{ type: "text", text: "review" }],
    }),
  );
});

test("a whitespace-only sandbox override holds nothing on an ACP harness", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const cwd = "/tmp/review";
  const draft = selectSpawnDirectory(cwd);
  draft.fields.setState({ advancedOverrides: { sandbox: "   " } });
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) => {
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    }));
    f.on("evener/launch/schema", () => ({
      options: [
        {
          field: "sandbox",
          wireField: "sandbox",
          label: "Sandbox",
          group: "sandbox",
          kind: "select",
          perLaunch: true,
          choices: ["", "off", "read-only", "workspace-write", "restricted"].map((value) => ({
            value,
            label: value,
          })),
        },
      ],
    }));
  });
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  await fillPrompt(user, "review");
  // A blank override is no confinement: nothing is held, nothing shows.
  expect(screen.getByTestId("spawn-effective-access").getAttribute("hidden")).not.toBeNull();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() =>
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toEqual({
      cwd,
      harness: acp.id,
      input: [{ type: "text", text: "review" }],
    }),
  );
});

test("a staged file starts on a target that accepts it and rides thread/start", async () => {
  const fake = readyClient();
  renderSpawn(fake);
  await settled();
  stageFile();
  await screen.findByTestId("spawn-attachments");
  expect(screen.queryByTestId("spawn-file-unsupported")).toBeNull();
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  const call = fake.calls.find((candidate) => candidate.method === "thread/start");
  const input = (call?.params as ThreadStartParams | undefined)?.input ?? [];
  expect(input).toContainEqual(
    expect.objectContaining({
      type: "file",
      name: "notes.pdf",
      mediaType: "application/pdf",
      data: "AQID",
      metadata: { marker: "1" },
    }),
  );
});

// The gate has three inputs and the temporal one is its own: until the host's
// harness catalog says which harnesses take files, a staged file holds Start
// even on a controller that advertised file input.
test("a staged file holds Start until the harness list says it takes files", async () => {
  const harnesses = deferred<{ data: { id: string; label: string; kind: string; fileInput: boolean }[] }>();
  const fake = readyClient((f) => {
    f.on("evener/harnesses/list", () => harnesses.promise);
  });
  renderSpawn(fake);
  await settled();
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/harnesses/list")).toBe(true));

  stageFile();
  await screen.findByTestId("spawn-file-unsupported");
  expect(screen.getByTestId("spawn-attachments")).toBeTruthy();
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(true);
  fireEvent.keyDown(promptField(), { key: "Enter", ctrlKey: true });
  await settled();
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);

  await act(async () =>
    harnesses.resolve({ data: [{ id: "evener", label: "evener", kind: "evener", fileInput: true }] }),
  );
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  const start = fake.calls.find((call) => call.method === "thread/start");
  expect((start?.params as ThreadStartParams | undefined)?.input ?? []).toContainEqual(
    expect.objectContaining({ type: "file", name: "notes.pdf", metadata: { marker: "1" } }),
  );
});

test("a file dropped while directory preflight is pending stays in the draft and never rides the earlier launch", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/preflight-file");
  const validation = deferred<{ path: string; valid: boolean }>();
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => {
    f.on("evener/path/validate", () => validation.promise);
    f.on("thread/start", () => started.promise);
  });
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "initial launch ");
  stageFile("before.pdf");
  await screen.findByRole("button", { name: "Remove before.pdf" });
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false));

  // Press Start; evener/path/validate is held.
  fireEvent.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/path/validate")).toBe(true));

  // Drop a second PDF while directory validation is in flight and wait for it to settle.
  stageFile("during-preflight.pdf");
  await screen.findByRole("button", { name: "Remove during-preflight.pdf" });
  await settled();

  // Directory validation succeeds and thread/start dispatches.
  await act(async () => validation.resolve({ path: "/tmp/preflight-file", valid: true }));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  const start = fake.calls.find((call) => call.method === "thread/start");
  const input = (start?.params as ThreadStartParams | undefined)?.input ?? [];
  expect(input.filter((item) => item.type === "file").map((item) => item.name)).toEqual(["before.pdf"]);

  // Completing the launch clears before.pdf and keeps during-preflight.pdf in the draft.
  await act(async () => started.resolve(startResponse("local:preflight-done")));
  expect(screen.queryByRole("button", { name: "Remove before.pdf" })).toBeNull();
  expect(screen.getByRole("button", { name: "Remove during-preflight.pdf" })).toBeTruthy();
  expect(promptField().textContent).toContain("[file 2]");
});

test("failed creation retains images and advanced/plugin settings through remount", async () => {
  installImageDecode({ mode: "settle" });
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
  const fake = readyClient((f) => {
    f.on("evener/launch/schema", () => ({
      options: [
        {
          field: "maxRounds",
          wireField: "maxRounds",
          label: "Max rounds",
          group: "general",
          kind: "integer",
          perLaunch: true,
        },
      ],
    }));
    f.on("evener/plugin/preview", () => SPAWN_PLUGIN_PREVIEW);
    f.on("thread/start", () => {
      throw new WireError("draft-start-failure", -32000);
    });
  });
  const mounted = renderSpawn(fake);
  await fillPrompt(user, "retained-sentinel");
  act(() => pastePngInto(promptField(), "retained.png"));
  await screen.findByRole("button", { name: "View retained.png" });
  expect(promptField().querySelector('[data-attachment-marker="1"]')?.textContent).toBe("[image 1]");
  await openDesktopPluginSelection(user);
  await user.click(screen.getByRole("switch", { name: "beta" }));
  await user.click(screen.getByText("Advanced"));
  await user.clear(screen.getByLabelText("Max rounds"));
  await user.type(screen.getByLabelText("Max rounds"), "7");
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false));
  await user.click(screen.getByTestId("spawn-submit"));
  expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1);
  await screen.findByText(/draft-start-failure/);
  mounted.unmount();
  renderSpawn(fake);
  expect(promptField().textContent).toBe("retained-sentinel[image 1]");
  expect(promptField().querySelector('[data-attachment-marker="1"]')?.textContent).toBe("[image 1]");
  expect(screen.getByRole("button", { name: "View retained.png" })).toBeTruthy();
  await user.click(screen.getByText("Advanced"));
  expect((screen.getByLabelText("Max rounds") as HTMLInputElement).value).toBe("7");
  await openDesktopPluginSelection(user);
  expect(screen.getByRole("switch", { name: "beta" }).getAttribute("aria-checked")).toBe("false");
  // Keeping the draft must not serialize its image into localStorage, nor its
  // prompt into the defaults of later sessions.
  const stored = Array.from({ length: localStorage.length }, (_, index) => {
    const key = localStorage.key(index) ?? "";
    return { key, value: localStorage.getItem(key) };
  });
  const defaults = stored.filter(({ key }) => key.startsWith(SPAWN_DEFAULTS_PREFIX));
  expect(JSON.stringify(defaults)).not.toContain("retained-sentinel");
  expect(JSON.stringify(stored)).not.toContain(btoa(String.fromCharCode(9, 9, 9)));
  fake.on("thread/start", () => startResponse("local:abc123"));
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false));
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  const submissions = fake.calls.filter((call) => call.method === "thread/start");
  expect(submissions).toHaveLength(2);
  expect(submissions[1]?.params).toEqual(submissions[0]?.params);
  expect(submissions[1]?.params).toMatchObject({ launchOverrides: { maxRounds: 7, enabledPlugins: ["alpha"] } });
});

test("a pasted image's marker renders as a pill while a typed literal stays prose", async () => {
  installImageDecode({ mode: "settle" });
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await fillPrompt(user, "typed [image 7]");
  expect(promptField().querySelectorAll("[data-attachment-marker]")).toHaveLength(0);
  act(() => pastePngInto(promptField(), "pasted.png"));
  await screen.findByRole("button", { name: "View pasted.png" });
  const pills = promptField().querySelectorAll("[data-attachment-marker]");
  expect(pills).toHaveLength(1);
  expect(pills[0]?.textContent).toBe("[image 1]");
  expect(pills[0]?.getAttribute("data-attachment-kind")).toBe("image");
});

test("successful submitted snapshot clears only its images and preserves newer edits after remount", async () => {
  installImageDecode({ mode: "settle" });
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  const mounted = renderSpawn(fake);
  await fillPrompt(user, "submitted-sentinel");
  act(() => pastePngInto(promptField(), "submitted.png"));
  await screen.findByRole("button", { name: "View submitted.png" });
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  mounted.unmount();
  renderSpawn(fake);
  // Sync ProseMirror's selection to the end before typing so its 20ms
  // mount-focus selection sync cannot outrace user.type()'s async click
  // selectionchange in jsdom and snap the caret back to offset 0.
  selectEditorText(promptField(), promptField().textContent?.length ?? 0);
  await user.type(promptField(), "-newer", { skipClick: true });
  act(() => pastePngInto(promptField(), "newer.png"));
  await screen.findByRole("button", { name: "View newer.png" });
  fireEvent.change(effortControl(), { target: { value: "high" } });
  await act(async () => started.resolve(startResponse("local:abc123")));
  expect(promptField().textContent).toBe("submitted-sentinel-newer[image 2]");
  expect(screen.queryByRole("button", { name: "View submitted.png" })).toBeNull();
  expect(screen.getByRole("button", { name: "View newer.png" })).toBeTruthy();
  expect((effortControl() as HTMLSelectElement).value).toBe("high");
  await visitSpawnURL("/new?dir=/tmp/draft-b");
  expect(screen.getByRole("button", { name: "View newer.png" })).toBeTruthy();
  await visitSpawnURL("/new?dir=/tmp/draft-a");
  expect(screen.getByRole("button", { name: "View newer.png" })).toBeTruthy();
});

test("late successful start removes only its staged marker and preserves an identical pasted literal", async () => {
  installImageDecode({ mode: "settle" });
  const user = setupUser();
  const started = deferred<ThreadStartResponse>();
  const client = readyClient((fake) => fake.on("thread/start", () => started.promise));
  window.history.pushState({}, "", "/new?dir=/tmp/literal-marker-a");
  renderSpawn(client);
  await fillPrompt(user, "go");
  act(() => pastePngInto(promptField(), "staged.png"));
  await screen.findByRole("button", { name: "View staged.png" });
  expect(promptField().textContent).toBe("go[image 1]");

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(client.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  await visitSpawnURL("/new?dir=/tmp/literal-marker-b");
  insertEditorTextAt(promptField(), 0, "[image 1] ");
  expect(promptField().textContent).toBe("[image 1] go[image 1]");

  await act(async () => started.resolve(startResponse("local:literal-marker")));

  expect(promptField().textContent).toBe("[image 1] go");
  expect(screen.queryByRole("button", { name: "View staged.png" })).toBeNull();
});

test("late successful start preserves a pasted literal after the staged marker was deleted", async () => {
  installImageDecode({ mode: "settle" });
  const user = setupUser();
  const started = deferred<ThreadStartResponse>();
  const client = readyClient((fake) => fake.on("thread/start", () => started.promise));
  window.history.pushState({}, "", "/new?dir=/tmp/deleted-marker-a");
  renderSpawn(client);
  await fillPrompt(user, "go");
  act(() => pastePngInto(promptField(), "deleted.png"));
  await screen.findByRole("button", { name: "View deleted.png" });

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(client.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  await visitSpawnURL("/new?dir=/tmp/deleted-marker-b");
  insertEditorTextAt(promptField(), 2, "", 11);
  expect(promptField().textContent).toBe("go");
  insertEditorTextAt(promptField(), 0, "[image 1] ");
  expect(promptField().textContent).toBe("[image 1] go");

  await act(async () => started.resolve(startResponse("local:deleted-marker")));

  expect(promptField().textContent).toBe("[image 1] go");
  expect(screen.queryByRole("button", { name: "View deleted.png" })).toBeNull();
});

test("late successful start preserves a shared attachment reusing a submitted marker", async () => {
  installCanvasStubs();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/marker-reuse-a");
  const startedA = deferred<ThreadStartResponse>();
  const fake = readyClient((f) =>
    f.on("thread/start", ({ cwd }) =>
      cwd === "/tmp/marker-reuse-a" ? startedA.promise : startResponse("local:marker-reuse-b"),
    ),
  );
  renderSpawn(fake);
  await fillPrompt(user, "submitted-a");
  act(() => pastePngInto(promptField(), "first.png"));
  await screen.findByRole("button", { name: "View first.png" });
  expect(promptField().textContent).toBe("submitted-a[image 1]");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));

  // Project B removes A's submitted tile and completes an empty attachment
  // snapshot, which restarts marker numbering at 1.
  await visitSpawnURL("/new?dir=/tmp/marker-reuse-b");
  await user.click(screen.getByRole("button", { name: "Remove first.png" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "View first.png" })).toBeNull());
  expect(promptField().textContent).toBe("submitted-a");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(2));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Amarker-reuse-b"));

  // A new tile staged after B's cleanup reuses marker 1. A's late completion
  // owns only the tile it submitted, not this newer tile or its prompt marker.
  await visitSpawnURL("/new?dir=/tmp/marker-reuse-b");
  expect(promptField().textContent).toBe("");
  act(() => pastePngInto(promptField(), "new.png"));
  await screen.findByRole("button", { name: "View new.png" });
  expect(promptField().textContent).toBe("[image 1]");

  await act(async () => startedA.resolve(startResponse("local:marker-reuse-a")));
  expect(promptField().textContent).toBe("[image 1]");
  expect(screen.getByRole("button", { name: "View new.png" })).toBeTruthy();
});

test.each([false, true])(
  "submitted launch markers preserve retained command and skill identities (remount: %s)",
  async (remount) => {
    installImageDecode({ mode: "settle" });
    const user = setupUser();
    const cwd = "/tmp/retained-launch-selections";
    window.history.pushState({}, "", `/new?dir=${cwd}`);
    const draft = selectSpawnDirectory(cwd);
    draft.fields.setState({
      prompt: "😀 /same /same /same",
      skillNames: ["same"],
      commandNames: ["same"],
      mentions: [
        { kind: "command", name: "same", offset: 3 },
        { kind: "skill", name: "same", offset: 9 },
      ],
    });
    const started = deferred<ThreadStartResponse>();
    const fake = readyClient((f) => f.on("thread/start", () => started.promise));
    const mounted = renderSpawn(fake);
    await settled();
    let editor = promptField();
    selectEditorText(editor, 0);
    act(() => pastePngInto(editor, "before.png"));
    await screen.findByRole("button", { name: "View before.png" });
    selectEditorText(editor, editor.textContent?.length ?? 0);
    act(() => pastePngInto(editor, "after.png"));
    await screen.findByRole("button", { name: "View after.png" });
    expect(editor.textContent).toBe("[image 1]😀 /same /same /same[image 2]");
    expect(within(editor).getAllByTestId("composer-command-chip")).toHaveLength(1);
    expect(within(editor).getAllByTestId("composer-skill-chip")).toHaveLength(1);
    await user.click(screen.getByTestId("spawn-submit"));
    await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
    if (remount) {
      mounted.unmount();
      renderSpawn(fake);
      await settled();
      editor = promptField();
    }
    selectEditorText(editor, editor.textContent?.length ?? 0);
    await user.paste(" later");
    await act(async () => started.resolve(startResponse("local:retained-launch")));

    expect.soft(editor.textContent).toBe("😀 /same /same /same later");
    expect.soft(within(editor).queryAllByTestId("composer-command-chip")).toHaveLength(1);
    expect.soft(within(editor).queryAllByTestId("composer-skill-chip")).toHaveLength(1);
    expect.soft(draft.fields.getState()).toMatchObject({
      prompt: "😀 /same /same /same later",
      skillNames: ["same"],
      commandNames: ["same"],
      mentions: [
        { kind: "command", name: "same", offset: 3 },
        { kind: "skill", name: "same", offset: 9 },
      ],
    });
    expect(screen.queryByRole("button", { name: "View before.png" })).toBeNull();
    expect(screen.queryByRole("button", { name: "View after.png" })).toBeNull();
    await visitSpawnURL(`/new?dir=${cwd}`);
    await user.click(screen.getByTestId("spawn-submit"));
    const submissions = fake.calls.filter((call) => call.method === "thread/start");
    expect(submissions).toHaveLength(2);
    expect(submissions[1]?.params).toMatchObject({
      input: [
        {
          type: "text",
          text: "😀 /same /same /same later",
          mentions: [
            { kind: "command", name: "same", offset: 3 },
            { kind: "skill", name: "same", offset: 9 },
          ],
        },
        { type: "skill", name: "same" },
        { type: "command", name: "same" },
      ],
    });
  },
);

test("editing the shared prompt under an ACP harness keeps native selections", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    })),
  );
  const cwd = "/tmp/acp-shared-selections";
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const draft = selectSpawnDirectory(cwd);
  draft.fields.setState({
    prompt: "😀 /same /same",
    skillNames: ["same"],
    commandNames: ["same"],
    mentions: [
      { kind: "skill", name: "same", offset: 3 },
      { kind: "command", name: "same", offset: 9 },
    ],
  });
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  await waitFor(() => expect(draft.fields.getState().harness).toBe(acp.id));

  const editor = promptField();
  selectEditorText(editor, editor.textContent?.length ?? 0);
  await user.paste(" later");

  expect(draft.fields.getState()).toMatchObject({
    prompt: "😀 /same /same later",
    skillNames: ["same"],
    commandNames: ["same"],
    mentions: [
      { kind: "skill", name: "same", offset: 3 },
      { kind: "command", name: "same", offset: 9 },
    ],
  });
});

test("an ACP plain-text paste does not activate a second matching skill", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    })),
  );
  const cwd = "/tmp/acp-duplicate-selection";
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const draft = selectSpawnDirectory(cwd);
  draft.fields.setState({ prompt: "😀 /review", skillNames: ["review"] });
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  await waitFor(() => expect(draft.fields.getState().harness).toBe(acp.id));

  const editor = promptField();
  selectEditorText(editor, editor.textContent?.length ?? 0);
  await user.paste(" /review");

  expect(draft.fields.getState()).toMatchObject({
    prompt: "😀 /review /review",
    skillNames: ["review"],
    mentions: [{ kind: "skill", name: "review", offset: 3 }],
  });
  await user.selectOptions(screen.getByLabelText("Harness"), "evener");
  await waitFor(() => expect(within(promptField()).getAllByTestId("composer-skill-chip")).toHaveLength(1));
});

test("an ACP plain-text prepend moves the surviving skill selection", async () => {
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    })),
  );
  const cwd = "/tmp/acp-prepended-selection";
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const draft = selectSpawnDirectory(cwd);
  draft.fields.setState({ prompt: "/review", skillNames: ["review"], harness: acp.id });
  renderSpawn(fake);
  await settled();

  insertEditorTextAt(promptField(), 0, "/review ");

  expect(draft.fields.getState()).toMatchObject({
    prompt: "/review /review",
    skillNames: ["review"],
    mentions: [{ kind: "skill", name: "review", offset: 8 }],
  });
});

test.each([
  { outcome: "success", remount: false },
  { outcome: "failure", remount: false },
  { outcome: "success", remount: true },
  { outcome: "failure", remount: true },
])(
  "pending image encode $outcome stays with the shared composer across navigation (remount: $remount)",
  async ({ outcome, remount }) => {
    installImageDecode({ mode: "settle" });
    const images: { onload: (() => void) | null; onerror: (() => void) | null }[] = [];
    vi.stubGlobal(
      "Image",
      class {
        onload: (() => void) | null = null;
        onerror: (() => void) | null = null;
        width = 4;
        height = 4;
        set src(_value: string) {
          images.push(this);
        }
      },
    );
    const user = setupUser();
    window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
    const fake = readyClient();
    const mounted = renderSpawn(fake);
    await fillPrompt(user, "draft-a-sentinel");
    act(() => pastePngInto(promptField(), "a.png"));
    expect(screen.getByRole("img", { name: "a.png (still processing)" })).toBeTruthy();
    if (remount) {
      mounted.unmount();
      renderSpawn(fake);
    }
    expect(screen.getByRole("img", { name: "a.png (still processing)" })).toBeTruthy();
    await user.click(screen.getByTestId("spawn-submit"));
    expect(fake.calls.some((call) => call.method === "thread/start")).toBe(false);
    selectEditorText(promptField(), promptField().textContent?.length ?? 0);
    await user.type(promptField(), "-newer", { skipClick: true });
    await visitSpawnURL("/new?dir=/tmp/draft-b");
    expect(promptField().textContent).toBe("draft-a-sentinel[image 1]-newer");
    expect(screen.getByRole("img", { name: "a.png (still processing)" })).toBeTruthy();
    act(() => pastePngInto(promptField(), "b.png"));
    // The shared attachment pipeline encodes one image at a time, so b.png
    // waits behind the still-pending a.png.
    expect(images).toHaveLength(1);
    expect(promptField().textContent).toBe("draft-a-sentinel[image 1]-newer[image 2]");
    await act(async () => {
      if (outcome === "success") images[0]?.onload?.();
      else images[0]?.onerror?.();
    });
    await waitFor(() => expect(images).toHaveLength(2));
    expect(screen.getByRole("img", { name: "b.png (still processing)" })).toBeTruthy();
    const expectedPrompt =
      outcome === "success" ? "draft-a-sentinel[image 1]-newer[image 2]" : "draft-a-sentinel[file 1]-newer[image 2]";
    expect(promptField().textContent).toBe(expectedPrompt);
    await visitSpawnURL("/new?dir=/tmp/draft-a");
    if (outcome === "success") {
      await screen.findByRole("button", { name: "View a.png" });
    } else {
      // A failed decode settles as a file when it is within the file cap, so
      // the tile and its kind-qualified marker survive in the shared composer.
      await screen.findByText("a.png");
    }
    expect(promptField().textContent).toBe(expectedPrompt);
    // b.png is still pending in the shared composer, so a submit attempt here
    // cannot fire even though the selected project differs from where it was
    // staged.
    await user.click(screen.getByTestId("spawn-submit"));
    expect(fake.calls.some((call) => call.method === "thread/start")).toBe(false);
    await act(async () => images[1]?.onload?.());
    await visitSpawnURL("/new?dir=/tmp/draft-b");
    await screen.findByRole("button", { name: "View b.png" });
    expect(promptField().textContent).toBe(expectedPrompt);
  },
);

test("resets the prompt and attachments after a successful spawn, but keeps sticky defaults", async () => {
  installImageDecode({ mode: "settle" });
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await settled();

  const prompt = screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement;
  await setWorkingDir(user, "/tmp/project");
  await fillPrompt(user, "do the thing");
  await act(async () => {
    pastePngInto(prompt);
  });
  await waitFor(() => expect(prompt.textContent).toBe("do the thing[image 1]"));
  await waitFor(() => expect(screen.getByRole("button", { name: /remove/i })).toBeTruthy());

  await user.click(screen.getByTestId("spawn-submit"));

  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));

  expect(prompt.textContent).toBe("");
  expect(screen.queryByRole("button", { name: /remove/i })).toBeNull();
  // Sticky default survives a successful spawn - only the
  // transient prompt/attachment state resets.
  expectWorkingDir("/tmp/project");
});

test("a failed spawn leaves the prompt and attachment staged (failure paths keep everything)", async () => {
  installImageDecode({ mode: "settle" });
  const user = setupUser();
  const fake = readyClient((f) => {
    f.on("thread/start", () => {
      throw new Error("boom");
    });
  });
  renderSpawn(fake);
  await settled();

  const prompt = screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement;
  await fillPrompt(user, "do the thing");
  await act(async () => {
    pastePngInto(prompt);
  });
  await waitFor(() => expect(prompt.textContent).toBe("do the thing[image 1]"));
  await waitFor(() => expect(screen.getByRole("button", { name: /remove/i })).toBeTruthy());

  await user.click(screen.getByTestId("spawn-submit"));

  await screen.findByText(/start failed/i);
  expect(prompt.textContent).toBe("do the thing[image 1]");
  expect(screen.getByRole("button", { name: /remove/i })).toBeTruthy();
  // The failure path resets busy on a thrown startThread, so the button stays
  // usable and the user can retry without reloading.
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false);
});

// The first-run worst moment - the hub is fine but no agent daemon could be
// reached for cwd (thread/start rejects with the hubLaunch WireError family,
// appwire.HubLaunchError's own discriminator). The raw launch-check text is
// replaced with copy a person can act on, distinct from a genuinely
// unreachable hub.
test("a spawn that fails because no agent daemon could be reached shows actionable copy, not the raw launch-check text", async () => {
  const user = setupUser();
  const fake = readyClient((f) => {
    f.on("thread/start", () => {
      throw new WireError("evener launch-check timed out", -32014, { evenerErrorInfo: "hubLaunch" });
    });
  });
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "do the thing");
  await user.click(screen.getByTestId("spawn-submit"));

  await screen.findByText(
    "Start failed: No agent daemon responded for this project. Start one by running evener in the repo, then retry.",
  );
  expect(screen.queryByText(/launch-check timed out/i)).toBeNull();
});

// The other failure family: the hub connection itself is down. This must keep
// the hub-unreachable sentence, not the daemon-missing copy above - the two
// are not interchangeable advice.
test("a spawn that fails because the hub connection is down keeps the hub-unreachable message", async () => {
  const user = setupUser();
  const fake = readyClient((f) => {
    f.on("thread/start", () => {
      throw new Error('AppwireClient: cannot call "thread/start" while state is "closed"');
    });
  });
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "do the thing");
  await user.click(screen.getByTestId("spawn-submit"));

  await screen.findByText("Start failed: Can't reach the hub right now.");
  expect(screen.queryByText(/AppwireClient/i)).toBeNull();
});

test("re-enables the Spawn button after a successful start (post-success state hygiene)", async () => {
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "do the thing");
  await user.click(screen.getByTestId("spawn-submit"));

  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));

  // Addressed by testid so a still-stuck Start fails on the loader assertion
  // below with a clear message rather than on a failed query.
  const button = screen.getByTestId("spawn-submit") as HTMLButtonElement;
  expect(within(button).queryByRole("status")).toBeNull();
  expect(button.disabled).toBe(false);
});

// Every exit from a launch attempt hands Start back: a path that leaves the
// busy flag set strands the button disabled on a pane that stays mounted.
function expectStartUsable(): void {
  const button = screen.getByTestId("spawn-submit") as HTMLButtonElement;
  expect(button.disabled).toBe(false);
  expect(within(button).queryByRole("status")).toBeNull();
}

test("a rejected thread/start toasts and leaves Start usable for a retry that starts", async () => {
  const user = setupUser();
  let attempts = 0;
  const fake = readyClient((f) => {
    f.on("thread/start", () => {
      attempts += 1;
      if (attempts === 1) throw new Error("start refused");
      return startResponse("local:abc123");
    });
  });
  window.history.pushState({}, "", "/new");
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "do the thing");
  await user.click(screen.getByTestId("spawn-submit"));

  await waitFor(() => expect(toastKinds()).toContain("error"));
  expect(window.location.pathname).not.toBe("/s/local%3Aabc123");
  expectStartUsable();

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  expect(attempts).toBe(2);
});

test("a failed directory creation toasts, closes the dialog and leaves Start usable", async () => {
  const user = setupUser();
  const fake = readyClient((f) => {
    f.on("evener/path/validate", () => ({
      path: "/tmp/new",
      valid: false,
      error: "stat /tmp/new: no such file or directory",
    }));
    f.on("evener/dirs/create", () => {
      throw new Error("create refused");
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/new");
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "go");
  await user.click(screen.getByTestId("spawn-submit"));
  await user.click(await screen.findByRole("button", { name: "Create & start" }));

  await waitFor(() => expect(toastKinds()).toContain("error"));
  expect(screen.queryByRole("button", { name: "Create & start" })).toBeNull();
  expect(fake.calls.some((c) => c.method === "thread/start")).toBe(false);
  expectStartUsable();
});

test("a remote /model value without a provider leaves Start usable", async () => {
  const user = setupUser();
  seedSources([
    { id: "local", label: "Local", kind: "local", online: true },
    { id: "buildbox", label: "buildbox", kind: "ssh", online: true },
  ]);
  const fake = readyClient();
  window.history.pushState({}, "", "/new?dir=/tmp/remote-bare-model");
  renderSpawn(fake);
  await settled();

  await chooseHost("buildbox");
  await user.type(promptField(), "/model foo");
  await user.keyboard("{Escape}");
  await user.click(screen.getByTestId("spawn-submit"));

  await waitFor(() => expect(toastKinds()).toContain("error"));
  await waitFor(() => expect(screen.getByText(/\/model: unknown value "foo"/)).toBeTruthy());
  expect(fake.calls.some((call) => call.method === "thread/start")).toBe(false);
  expectStartUsable();
});

// --- staged attachments are tiles, not text chips --------------------------
//
// Spawn stages images through the composer's own useAttachments pipeline, and
// renders them the composer's way too: the shared AttachmentTile, one element
// shape from paste to send. The composer's own pending tile stays deliberately
// static (widgets/skeleton's honest-liveness rule).

test("a settled attachment renders as a thumbnail tile, not a text chip", async () => {
  installImageDecode({ mode: "settle" });
  renderSpawn(readyClient());
  await settled();

  const prompt = screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement;
  await act(async () => {
    pastePngInto(prompt, "shot.png");
  });
  await waitFor(() => expect(prompt.textContent).toBe("[image 1]"));

  // The whole thumbnail is the control that opens the lightbox, named for the
  // file it shows - the composer's tile exactly.
  const openButton = await screen.findByRole("button", { name: "View shot.png" });
  expect((openButton.querySelector("img") as HTMLImageElement).src).toMatch(/^blob:/);
  // The filename is the tile's accessible name, not chip text on the page.
  expect(screen.queryByText("shot.png")).toBeNull();
});

test("a pending attachment is the same tile, and says nothing about its progress", async () => {
  // The decode never settles either way, which is what pins this test to the
  // pending state. The marker text lands synchronously with the paste, so
  // waiting on it under a settling decode can return either side of the
  // transition.
  installImageDecode({ mode: "stall" });
  renderSpawn(readyClient());
  await settled();

  const prompt = screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement;
  await act(async () => {
    pastePngInto(prompt, "shot.png");
  });
  await waitFor(() => expect(prompt.textContent).toBe("[image 1]"));

  // An empty slot the thumbnail will fill, named so a screen reader hears
  // which attachment is holding things up, with its remove button already
  // present - the same tile the settled case draws.
  expect(screen.getByRole("img", { name: "shot.png (still processing)" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Remove shot.png" })).toBeTruthy();
  // The tile IS the pending signal. No visible words claiming a progress this
  // UI cannot actually report.
  expect(screen.queryByText(/processing/i)).toBeNull();
});

// The tile invariant, at the Spawn seam. Pending and settled are the SAME
// element tree at the same list position, so React updates the remove button
// instead of unmounting it, and a user holding tab-focus on it when the decode
// lands keeps that focus. This asserts the mechanism (the identical node is
// still focused), not a side effect: an implementation that remounted an
// identically-labelled button would satisfy "a focused remove button exists"
// while still dropping the user's focus.
test("focus on a staged attachment's remove button survives its decode settling", async () => {
  // The decode settles on demand rather than on a microtask (settle) or never
  // (stall). release() resolves only once the whole encode chain has actually
  // delivered its bytes, so the pending -> settled transition can be awaited
  // as a real completion instead of polled for.
  const gate = installImageDecode({ mode: "gated" });
  renderSpawn(readyClient());
  await settled();

  const prompt = screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement;
  await act(async () => {
    pastePngInto(prompt, "shot.png");
  });
  const removeButton = screen.getByRole("button", { name: "Remove shot.png" });
  await act(async () => {
    removeButton.focus();
  });
  expect(document.activeElement).toBe(removeButton);

  await act(async () => {
    await gate.release();
  });

  // The transition really happened: the tile now offers the decoded image, so
  // the assertions below are about the settled state, not a decode that
  // quietly never landed.
  expect(screen.getByRole("button", { name: "View shot.png" })).toBeTruthy();
  expect(removeButton.isConnected).toBe(true);
  expect(document.activeElement).toBe(removeButton);
});

// Three clicks in the same tick must spawn only one session. `disabled={busy}`
// alone is not a re-entrancy guard - `busy` is React state, and its read inside
// handleSpawn's closure only reflects whatever was committed as of the LAST
// render. Three clicks fired in the same tick (fireEvent is synchronous,
// unlike userEvent.click, which awaits between pointer events and lets React
// flush a render in between) all reach handleSpawn before the first click's
// setBusy(true) commits; the synchronous busyRef guard set on the first click
// makes the others return, so only one thread/start fires.
test("Three clicks in the same tick still spawn only one session", async () => {
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "do the thing");

  const button = screen.getByTestId("spawn-submit") as HTMLButtonElement;
  act(() => {
    fireEvent.click(button);
    fireEvent.click(button);
    fireEvent.click(button);
  });

  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));

  expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(1);
});

test("A successful spawn releases the guard for the next one", async () => {
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "first session");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(1));

  // The Spawn pane is a dockview singleton that can stay mounted behind the
  // session pane doSpawn navigates to (see doSpawn's own comment on the
  // sticky-defaults reset) - a second Start on the SAME mounted instance must
  // not be permanently blocked by the first success's guard release.
  await fillPrompt(user, "second session");
  await user.click(screen.getByTestId("spawn-submit"));

  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(2));
});

// The busy "Spawning…" state gets the Loader widget (widgets/loader) instead
// of static text - a genuinely indeterminate, user-initiated wait is exactly
// what Loader exists for.
test("shows a Loader, not static text, while the spawn request is in flight", async () => {
  const user = setupUser();
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  const fake = readyClient((f) => {
    f.on("thread/start", async () => {
      await gate;
      return startResponse("local:abc123");
    });
  });
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "do the thing");
  await user.click(screen.getByTestId("spawn-submit"));

  const button = await screen.findByTestId("spawn-submit");
  expect(within(button).getByRole("status").getAttribute("aria-label")).toBeTruthy();

  release();
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
});

// A preserved effort the fallback ladder cannot name is a lie on screen. The
// stale-effort effect deliberately skips when the catalog has no ladder for the
// model (knownEffortLevels === null): the fallback is a guess, and clobbering a
// sticky default on a guess would lose the user's setting. The options come
// from that guess too, so a preserved effort like xhigh must appear in the
// select even when the fallback ladder omits it, and thread/start receives the
// value the select displays. What is shown and what is sent must be the same
// value.
test("an effort the fallback ladder cannot name is still offered, not silently sent as (default)", async () => {
  const user = setupUser();
  scriptModelList([
    {
      provider: "openai",
      model: "gpt-5",
      displayName: "openai/gpt-5",
      supportsReasoning: true,
      reasoningEffortLevels: ["minimal", "low", "medium", "high", "xhigh", "max"],
    },
    // No reasoning metadata at all: catalogEffortLevels returns null here, so
    // the select falls back to the guessed minimal/low/medium/high ladder.
    { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "anthropic/claude-sonnet-4-5" },
  ]);
  let started: ThreadStartParams | undefined;
  renderSpawn(
    readyClient((fake) => {
      fake.on("thread/start", (params) => {
        started = params;
        return startResponse("local:abc123");
      });
    }),
  );
  await settled();

  await pickModel(user, "gpt-5", "openai/gpt-5");
  await waitFor(() => expect(effortOptionValues()).toContain("xhigh"));
  await user.selectOptions(effortSelect(), "xhigh");

  await pickModel(user, "sonnet", "anthropic/claude-sonnet-4-5");
  // The fallback ladder took over (it starts at "minimal", the real one did
  // not) and still offers the preserved level, because state still holds it.
  await waitFor(() => expect(effortOptionValues()).toContain("minimal"));
  expect(effortOptionValues()).toContain("xhigh");

  const displayed = effortSelect().value;
  expect(displayed).toBe("xhigh");

  await fillPrompt(user, "go");
  await user.click(screen.getByRole("button", { name: "Start" }));
  await waitFor(() => expect(started).toBeDefined());
  expect(started?.reasoningEffort ?? "").toBe(displayed);
});

// The model catalog follows the committed directory, not the picker's draft.
test("typing a working directory reloads the model catalog only after confirmation", async () => {
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await settled();
  await waitFor(() => expect(fake.calls.some((call) => call.method === "model/list")).toBe(true));

  // Global cleanup can run before the initial directory-scoped catalog load.
  await waitFor(() => expect(modelListRequests(fake).some((params) => Object.hasOwn(params, "cwd"))).toBe(true));
  const baseline = fake.calls.filter((call) => call.method === "model/list").length;
  await user.click(await openWorkingDir());
  const input = await screen.findByRole("textbox", { name: "Path" });
  await user.clear(input);
  await user.type(input, "/tmp/some/project{Enter}");
  const confirm = screen.getByRole("button", { name: "Use this folder" });
  await waitFor(() => expect((confirm as HTMLButtonElement).disabled).toBe(false));
  expect(fake.calls.filter((call) => call.method === "model/list")).toHaveLength(baseline);
  await user.click(confirm);

  await waitFor(() =>
    expect(fake.calls.filter((call) => call.method === "model/list").at(-1)?.params).toMatchObject({
      cwd: "/tmp/some/project",
    }),
  );
  expect(fake.calls.filter((call) => call.method === "model/list")).toHaveLength(baseline + 1);
});

test.each(["desktop", "mobile"])("%s directory picker follows route directory changes while open", async (surface) => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=%2Fhome%2Fme%2Fapp");
  renderSpawn(readyClient());
  await settled();
  await waitFor(() => expectWorkingDir("/home/me/app"));
  await user.click(
    surface === "desktop"
      ? await openWorkingDir()
      : screen.getByLabelText(/^Working directory:/, { selector: "button:not(#spawn-cwd)" }),
  );
  const input = await screen.findByRole("textbox", { name: "Path" });
  await settled();
  await user.clear(input);
  await user.type(input, "/uncommitted");
  await act(async () => {
    window.history.pushState({}, "", "/new?dir=%2Fhome%2Fother");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });
  await waitFor(() =>
    expect((screen.getByRole("textbox", { name: "Path" }) as HTMLInputElement).value).toBe("/home/other"),
  );
  const confirm = screen.getByRole("button", { name: "Use this folder" });
  await waitFor(() => expect((confirm as HTMLButtonElement).disabled).toBe(false));
  await user.click(confirm);
  expectWorkingDir("/home/other");
});

function capableClient(configure?: (fake: FakeClient) => void) {
  return readyClient((fake) => {
    const init = fake.initializeResult;
    if (!init) throw new Error("missing initializeResult");
    fake.scriptHandshake({
      ...init,
      features: { ...init.features, threadStartIdempotency: true },
    });
    configure?.(fake);
  });
}

test("reuses clientMutationId across transient failures, rotates on edit, and clears on success", async () => {
  installImageDecode({ mode: "settle" });
  const user = setupUser();
  let attempts = 0;
  const fake = capableClient((f) => {
    f.on("thread/start", () => {
      attempts += 1;
      if (attempts <= 2) throw new Error("socket dropped");
      return startResponse("local:recovered");
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/retry-web");
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "first attempt");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(toastKinds()).toContain("error"));
  const draft = selectSpawnDirectory("/tmp/retry-web");
  const firstId = (fake.calls.filter((c) => c.method === "thread/start")[0]?.params as ThreadStartParams | undefined)
    ?.clientMutationId;
  expect(firstId).toBeTruthy();
  expect(draft.fields.getState().pendingStart?.clientMutationId).toBe(firstId);

  // Unchanged retry reuses the exact same clientMutationId.
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(2));
  const secondId = (fake.calls.filter((c) => c.method === "thread/start")[1]?.params as ThreadStartParams | undefined)
    ?.clientMutationId;
  expect(secondId).toBe(firstId);

  // Editing any field (prompt, manager, overrides, attachments, model, cwd) mints a fresh clientMutationId.
  await fillPrompt(user, "edited prompt");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Arecovered"));
  const thirdId = (fake.calls.filter((c) => c.method === "thread/start")[2]?.params as ThreadStartParams | undefined)
    ?.clientMutationId;
  expect(thirdId).toBeTruthy();
  expect(thirdId).not.toBe(firstId);
  expect(draft.fields.getState().pendingStart).toBeNull();
});

test("mints a fresh clientMutationId when non-prompt launch fields change after a transient failure", async () => {
  installImageDecode({ mode: "settle" });
  const user = setupUser();
  const fake = capableClient((f) => {
    f.on("evener/launch/schema", () => ({
      options: [
        {
          field: "maxRounds",
          wireField: "maxRounds",
          label: "Max rounds",
          group: "general",
          kind: "integer",
          perLaunch: true,
        },
      ],
    }));
    f.on("thread/start", () => {
      throw new Error("transient drop");
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/retry-fields");
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "keep prompt");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(1));

  // Edit Manager choice -> fresh ID.
  await user.click(screen.getByText("Advanced"));
  const managerRole = within(screen.getByTestId("spawn-advanced-options")).getByTestId("spawn-manager-role");
  const managerChoices = within(within(managerRole).getByRole("radiogroup")).getAllByRole("radio");
  await user.click(managerChoices[1] as HTMLElement);
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(2));

  // Edit advanced override -> fresh ID.
  await user.clear(screen.getByLabelText("Max rounds"));
  await user.type(screen.getByLabelText("Max rounds"), "9");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(3));

  // Edit attachment -> fresh ID.
  act(() => pastePngInto(promptField(), "shot.png"));
  await screen.findByRole("button", { name: "View shot.png" });
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(4));

  // Change model -> fresh ID.
  await pickModel(user, "gpt-5", "openai/gpt-5");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(5));

  // Change cwd -> fresh ID.
  await setWorkingDir(user, "/tmp/retry-fields-2");
  await fillPrompt(user, "keep prompt");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(6));

  const ids = fake.calls
    .filter((c) => c.method === "thread/start")
    .map((c) => (c.params as ThreadStartParams).clientMutationId);
  expect(new Set(ids).size).toBe(6);
});

test("clears pendingStart on notAccepted and blocked failures, and omits clientMutationId on older hubs", async () => {
  const user = setupUser();
  let attempt = 0;
  const fake = capableClient((f) => {
    f.on("thread/start", () => {
      attempt += 1;
      if (attempt === 1) {
        throw new WireError("bad cwd", -32602, { evenerErrorInfo: "invalidParams", mutationOutcome: "notAccepted" });
      }
      if (attempt === 2) {
        throw new WireError("uncertain", -32000, {
          evenerErrorInfo: "mutationOutcomeUnknown",
          mutationOutcome: "unknown",
          retryDisposition: "blocked",
        });
      }
      return startResponse("local:after-clear");
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/clear-web");
  const mounted = renderSpawn(fake);
  await settled();

  await fillPrompt(user, "same text");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(1));
  const draft = selectSpawnDirectory("/tmp/clear-web");
  expect(draft.fields.getState().pendingStart).toBeNull();

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(2));
  expect(draft.fields.getState().pendingStart).toBeNull();

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aafter-clear"));
  const ids = fake.calls
    .filter((c) => c.method === "thread/start")
    .map((c) => (c.params as ThreadStartParams).clientMutationId);
  expect(new Set(ids).size).toBe(3);

  // Older hub without threadStartIdempotency omits clientMutationId.
  mounted.unmount();
  const olderFake = readyClient();
  renderSpawn(olderFake);
  await settled();
  await fillPrompt(user, "legacy");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(olderFake.calls.filter((c) => c.method === "thread/start")).toHaveLength(1));
  const legacyParams = olderFake.calls.find((c) => c.method === "thread/start")?.params as Record<string, unknown>;
  expect("clientMutationId" in legacyParams).toBe(false);
});

// A hub that cannot reach the host refuses a start without knowing what an
// earlier, unanswered press of it did there.
const HOST_UNREACHABLE = new WireError("host unreachable", -32014, {
  evenerErrorInfo: "sessionUnavailable",
  mutationOutcome: "notAccepted",
  retryDisposition: "none",
});

async function startIdsAcross(failures: readonly Error[]): Promise<(string | undefined)[]> {
  const user = setupUser();
  let attempts = 0;
  const fake = capableClient((f) => {
    f.on("thread/start", () => {
      const failure = failures[attempts];
      attempts += 1;
      if (failure) throw failure;
      return startResponse("local:started");
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/unreachable-host");
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "run it once");
  for (let press = 1; press <= failures.length + 1; press += 1) {
    await waitFor(expectStartUsable);
    await user.click(screen.getByTestId("spawn-submit"));
    await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(press));
  }
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Astarted"));
  return fake.calls
    .filter((c) => c.method === "thread/start")
    .map((c) => (c.params as ThreadStartParams).clientMutationId);
}

test("an unreachable host's refusal keeps the key of a start whose answer was lost", async () => {
  const ids = await startIdsAcross([
    new Error("AppwireClient: socket closed (code 1006)"),
    HOST_UNREACHABLE,
    new ClientNotReadyError("not ready"),
    HOST_UNREACHABLE,
  ]);
  expect(ids[0]).toBeTruthy();
  expect(new Set(ids).size).toBe(1);
});

test.each([
  ["the first press", [HOST_UNREACHABLE]],
  ["a press after one that never left", [new ClientNotReadyError("not ready"), HOST_UNREACHABLE]],
])("an unreachable host's refusal of %s is final", async (_label, failures) => {
  const ids = await startIdsAcross(failures);
  expect(ids.at(-1)).toBeTruthy();
  expect(ids.at(-1)).not.toBe(ids.at(-2));
});

test("keys capable remote hosts across retries while keeping older and unsettled remote hosts keyless", async () => {
  const user = setupUser();
  seedSources([
    { id: "local", label: "Local", kind: "local", online: true, threadStartIdempotency: true },
    { id: "cap-host", label: "cap-host", kind: "appwire", online: true, threadStartIdempotency: true },
    { id: "old-host", label: "old-host", kind: "appwire", online: true, threadStartIdempotency: false },
  ]);
  let capAttempts = 0;
  const fake = capableClient((f) => {
    f.on("thread/start", (params) => {
      if (params.source === "cap-host") {
        capAttempts += 1;
        if (capAttempts === 1) throw new Error("ssh drop");
        return startResponse("cap-host:ok1");
      }
      return startResponse("old-host:ok1");
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/remote-idem");
  renderSpawn(fake);
  await settled();

  // Capable remote: keyed and retried with identical clientMutationId.
  await chooseHost("cap-host");
  await fillPrompt(user, "run on cap");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(toastKinds()).toContain("error"));
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(window.location.pathname).toBe("/s/cap-host%3Aok1"));
  const capStarts = fake.calls.filter((c) => c.method === "thread/start").map((c) => c.params as ThreadStartParams);
  expect(capStarts).toHaveLength(2);
  expect(capStarts[0]?.source).toBe("cap-host");
  expect(capStarts[0]?.clientMutationId).toBeTruthy();
  expect(capStarts[1]?.clientMutationId).toBe(capStarts[0]?.clientMutationId);

  // Older remote: omitted / keyless.
  await visitSpawnURL("/new?dir=/tmp/remote-legacy");
  await settled();
  await chooseHost("old-host");
  await fillPrompt(user, "run on old");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(window.location.pathname).toBe("/s/old-host%3Aok1"));
  const oldParams = fake.calls.filter((c) => c.method === "thread/start").at(-1)?.params as Record<string, unknown>;
  expect(oldParams.source).toBe("old-host");
  expect("clientMutationId" in oldParams).toBe(false);

  // Unsettled manifest for a remote draft stays keyless.
  await visitSpawnURL("/new?dir=/tmp/remote-unsettled&host=cap-host");
  await act(async () => seedSources([]));
  await settled();
  await fillPrompt(user, "run while manifest unsettled");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() =>
    expect(
      fake.calls.filter((c) => c.method === "thread/start" && (c.params as ThreadStartParams).source === "cap-host"),
    ).toHaveLength(3),
  );
  const unsettledParams = fake.calls.filter((c) => c.method === "thread/start").at(-1)?.params as Record<
    string,
    unknown
  >;
  expect(unsettledParams.source).toBe("cap-host");
  expect("clientMutationId" in unsettledParams).toBe(false);
});

test.each([
  [
    "request timeout",
    new RequestTimeoutError('AppwireClient: "thread/start" timed out after 180000ms'),
    "uncertain-timeout",
  ],
  ["dropped socket", new Error("AppwireClient: socket closed (code 1006)"), "uncertain-disconnected"],
])(
  "preserves prompt, attachment, and clientMutationId across %s and clears them on replay",
  async (_label, err, expectedReason) => {
    installImageDecode({ mode: "settle" });
    const user = setupUser();
    let startAttempts = 0;
    const fake = capableClient((f) => {
      f.on("thread/start", () => {
        startAttempts += 1;
        if (startAttempts === 1) throw err;
        return startResponse("local:replayed-ok");
      });
    });
    window.history.pushState({}, "", "/new?dir=/tmp/uncertain-start");
    renderSpawn(fake);
    await settled();

    await fillPrompt(user, "check pairing flow");
    act(() => pastePngInto(promptField(), "dialog.png"));
    await screen.findByRole("button", { name: "View dialog.png" });
    await user.click(screen.getByTestId("spawn-submit"));

    await waitFor(() => expect(toastKinds()).toContain("error"));
    expect(toastReasons()).toContain(expectedReason);
    expect(window.location.pathname).toBe("/new");
    expectStartUsable();

    const draft = selectSpawnDirectory("/tmp/uncertain-start");
    const firstId = (fake.calls.filter((c) => c.method === "thread/start")[0]?.params as ThreadStartParams | undefined)
      ?.clientMutationId;
    expect(firstId).toBeTruthy();
    expect(draft.fields.getState().pendingStart?.clientMutationId).toBe(firstId);
    expect(promptField().textContent).toContain("check pairing flow");
    expect(screen.getByRole("button", { name: "View dialog.png" })).toBeTruthy();

    // Retrying replays the exact key, clears transient draft state, and opens the session.
    await user.click(screen.getByTestId("spawn-submit"));
    await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Areplayed-ok"));
    const starts = fake.calls.filter((c) => c.method === "thread/start").map((c) => c.params as ThreadStartParams);
    expect(starts).toHaveLength(2);
    expect(starts[1]?.clientMutationId).toBe(firstId);
    expect(draft.fields.getState().pendingStart).toBeNull();
    expect(draft.fields.getState().prompt).toBe("");
    expect(draft.attachments.getState().items).toHaveLength(0);
  },
);

test("a pre-dispatch directory creation error does not clear an earlier pendingStart key", async () => {
  const user = setupUser();
  let startAttempts = 0;
  let validateAttempts = 0;
  let createAttempts = 0;
  const fake = capableClient((f) => {
    f.on("evener/path/validate", ({ path }) => {
      validateAttempts += 1;
      // Second submit offers directory creation; first and third proceed directly.
      if (validateAttempts === 2) {
        return { path, valid: false, error: "stat /tmp/preflight-guard: no such file or directory" };
      }
      return { path, valid: true };
    });
    f.on("evener/dirs/create", () => {
      createAttempts += 1;
      throw new WireError("create-not-accepted", -32602, { mutationOutcome: "notAccepted" });
    });
    f.on("thread/start", () => {
      startAttempts += 1;
      if (startAttempts === 1) {
        throw new RequestTimeoutError('AppwireClient: "thread/start" timed out after 180000ms');
      }
      return startResponse("local:after-create-error");
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/preflight-guard");
  renderSpawn(fake);
  await settled();
  validateAttempts = 0;

  await fillPrompt(user, "keep idempotency key");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(1));
  const draft = selectSpawnDirectory("/tmp/preflight-guard");
  const firstId = draft.fields.getState().pendingStart?.clientMutationId;
  expect(firstId).toBeTruthy();

  // Retry 1 fails inside evener/dirs/create with notAccepted before thread/start is sent:
  // the earlier pendingStart key must survive.
  await user.click(screen.getByTestId("spawn-submit"));
  await user.click(await screen.findByRole("button", { name: "Create & start" }));
  await waitFor(() => expect(createAttempts).toBe(1));
  await waitFor(() => expectStartUsable());
  expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(1);
  expect(draft.fields.getState().pendingStart?.clientMutationId).toBe(firstId);

  // Retry 2 reaches thread/start with the exact original clientMutationId.
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aafter-create-error"));
  const starts = fake.calls.filter((c) => c.method === "thread/start").map((c) => c.params as ThreadStartParams);
  expect(starts).toHaveLength(2);
  expect(starts[1]?.clientMutationId).toBe(firstId);
});

test("a staged file's blocked reason renders once, as the file notice", async () => {
  const fake = readyClient((f) => {
    const initialize = f.initializeResult;
    if (initialize !== null) {
      f.scriptHandshake({ ...initialize, features: { ...initialize.features, fileInput: false } });
    }
  });
  renderSpawn(fake);
  await settled();
  stageFile();
  await screen.findByTestId("spawn-file-unsupported");
  expect(screen.queryByTestId("spawn-start-reason")).toBeNull();
});

// An ACP harness that advertised select-type options offers Model and Effort
// rows; the chosen values ride thread/start as initial config options.
test("an ACP harness with advertised selectors starts with the chosen model and effort", async () => {
  const user = setupUser();
  const acp = {
    id: "review-agent",
    kind: "acp",
    label: "Reviewer",
    configOptions: ACP_CONFIG_OPTIONS,
  };
  const cwd = "/tmp/review";
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    })),
  );
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  await screen.findByTestId("spawn-model-trigger");
  await waitFor(() => expect(effortSelect().value).toBe(""));
  await pickModel(user, "opus", "Opus");
  await user.selectOptions(effortSelect(), "High");
  await fillPrompt(user, "review");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() =>
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toEqual({
      cwd,
      harness: acp.id,
      input: [{ type: "text", text: "review" }],
      configOptions: [
        { configId: "model", value: "opus" },
        { configId: "effort", value: "high" },
      ],
    }),
  );
});

// The ACP selectors live in the same composer slots as the regular model and
// effort controls: the shared model trigger (not a raw harness Select) and the
// quiet ReasoningEffortControl, with the model hugging the row's far end in
// the same shared slot.
test("an ACP harness uses the regular model and effort widgets in the composer control row", async () => {
  const user = setupUser();
  const acp = {
    id: "review-agent",
    kind: "acp",
    label: "Reviewer",
    configOptions: ACP_CONFIG_OPTIONS,
  };
  const cwd = "/tmp/review-parity";
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    })),
  );
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();
  const nativeSlot = screen.getByTestId("spawn-model-slot");
  expect(within(nativeSlot).getByTestId("spawn-model-trigger")).toBeTruthy();

  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);

  const acpSlot = await screen.findByTestId("spawn-model-slot");
  expect(within(acpSlot).getByTestId("spawn-model-trigger")).toBeTruthy();
  const effortControlNode = screen.getByTestId("spawn-effort");
  expect(effortControlNode.getAttribute("data-effort-control")).not.toBeNull();

  await user.click(modelTrigger());
  expect(await screen.findByRole("listbox", { name: "Model" })).toBeTruthy();
});

// A descriptor without cached options asks the host to probe the harness;
// untouched defaults are left to the harness so discovery arriving during an
// uncertain start never changes the retry fingerprint or clientMutationId.
test("a harness without cached options is probed on selection and leaves untouched defaults omitted", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const cwd = "/tmp/review";
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) => {
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    }));
    f.on("evener/harness/options", () => ({
      options: [
        {
          id: "model",
          label: "Model",
          category: "model",
          currentValue: "default",
          values: [
            { value: "default", label: "Default" },
            { value: "opus", label: "Opus" },
          ],
        },
      ],
    }));
  });
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  await screen.findByTestId("spawn-model-trigger");
  expect(screen.queryByLabelText("Prompt reasoning effort")).toBeNull();
  expect(fake.calls.find((call) => call.method === "evener/harness/options")?.params).toEqual({
    harness: acp.id,
  });
  expect(modelValue().textContent).toContain("Default");
  await fillPrompt(user, "review");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() =>
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toEqual({
      cwd,
      harness: acp.id,
      input: [{ type: "text", text: "review" }],
    }),
  );
});

test("option discovery completing after an uncertain start keeps the retry clientMutationId stable", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const cwd = "/tmp/review-retry";
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const optionsGate = deferred<HarnessOptionsResponse>();
  const secondStart = deferred<ThreadStartResponse>();
  let startAttempt = 0;
  const fake = capableClient((f) => {
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    }));
    f.on("evener/harness/options", () => optionsGate.promise);
    f.on("thread/start", () => {
      startAttempt += 1;
      if (startAttempt === 1) {
        return Promise.reject(new Error("connection dropped"));
      }
      return secondStart.promise;
    });
  });
  installImageDecode({ mode: "settle" });
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  await fillPrompt(user, "retry-me");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));

  // Discovery finishes before the user presses Start again without changing
  // any selector; the retry must reuse the exact same clientMutationId.
  optionsGate.resolve({
    options: [
      {
        id: "model",
        label: "Model",
        category: "model",
        currentValue: "default",
        values: [
          { value: "default", label: "Default" },
          { value: "opus", label: "Opus" },
        ],
      },
    ],
  });
  await screen.findByTestId("spawn-model-trigger");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(2));
  const [first, second] = fake.calls.filter((call) => call.method === "thread/start");
  const firstParams = first?.params as Record<string, unknown> | undefined;
  const secondParams = second?.params as Record<string, unknown> | undefined;
  expect(firstParams?.clientMutationId).toBeTruthy();
  expect(secondParams?.clientMutationId).toBe(firstParams?.clientMutationId);
  expect(secondParams?.configOptions).toBeUndefined();
});

// Compact web unmounts New Session when navigating away (for example to
// Settings); explicit ACP model and effort choices stay with the draft.
test("chosen ACP model and effort survive a pane unmount and remount", async () => {
  const user = setupUser();
  const acp = {
    id: "review-agent",
    kind: "acp",
    label: "Reviewer",
    configOptions: ACP_CONFIG_OPTIONS,
  };
  const cwd = "/tmp/review-remount";
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    })),
  );
  installImageDecode({ mode: "settle" });
  const first = renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  await screen.findByTestId("spawn-model-trigger");
  await pickModel(user, "opus", "Opus");
  await user.selectOptions(effortSelect(), "High");
  first.unmount();

  renderSpawn(fake);
  await settled();
  await screen.findByTestId("spawn-model-trigger");
  const effort = effortSelect();
  expect(modelValue().textContent).toContain("Opus");
  expect(effort.value).toBe("High");
  await fillPrompt(user, "after-remount");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() =>
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toEqual({
      cwd,
      harness: acp.id,
      input: [{ type: "text", text: "after-remount" }],
      configOptions: [
        { configId: "model", value: "opus" },
        { configId: "effort", value: "high" },
      ],
    }),
  );
});

const HARNESS_DIAGNOSTIC = {
  id: "diag-1",
  launcher: "hub",
  class: "exited",
  headline: "HEADLINE-MARKER",
  nextStep: "NEXT-STEP-MARKER",
  elapsedMs: 10,
  exit: {},
  resolution: {},
};

test("a refused harness start shows its diagnostic and keeps the draft retryable", async () => {
  const user = setupUser();
  const fake = capableClient((f) => {
    f.on("thread/start", (params) => {
      throw new WireError("harness refused", -32014, {
        evenerErrorInfo: "actionUnavailable",
        mutationOutcome: "notAccepted",
        clientMutationId: params.clientMutationId,
        diagnostic: HARNESS_DIAGNOSTIC,
        diagnosticText: "TEXT-MARKER",
      });
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/harness-refused");
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "keep this prompt");
  await user.click(screen.getByTestId("spawn-submit"));
  const notice = await screen.findByTestId("spawn-harness-diagnostic");
  expect(notice.textContent).toContain("HEADLINE-MARKER");
  expectStartUsable();
  expect(promptField().textContent).toContain("keep this prompt");
  expect(selectSpawnDirectory("/tmp/harness-refused").fields.getState().pendingStart).toBeNull();
});

test("an uncertain harness start shows its diagnostic", async () => {
  const user = setupUser();
  const fake = capableClient((f) => {
    f.on("thread/start", () => {
      throw new WireError("harness uncertain", -32000, {
        evenerErrorInfo: "mutationOutcomeUnknown",
        mutationOutcome: "unknown",
        retryDisposition: "blocked",
        diagnostic: HARNESS_DIAGNOSTIC,
      });
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/harness-uncertain");
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "uncertain prompt");
  await user.click(screen.getByTestId("spawn-submit"));
  const notice = await screen.findByTestId("spawn-harness-diagnostic");
  expect(notice.textContent).toContain("HEADLINE-MARKER");
});

test("the next start clears the harness diagnostic", async () => {
  const user = setupUser();
  let attempts = 0;
  const second = deferred<ThreadStartResponse>();
  const fake = capableClient((f) => {
    f.on("thread/start", () => {
      attempts += 1;
      if (attempts === 1) {
        throw new WireError("harness refused", -32014, {
          mutationOutcome: "notAccepted",
          diagnostic: HARNESS_DIAGNOSTIC,
        });
      }
      return second.promise;
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/harness-clears");
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "retry me");
  await user.click(screen.getByTestId("spawn-submit"));
  await screen.findByTestId("spawn-harness-diagnostic");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "thread/start")).toHaveLength(2));
  expect(screen.queryByTestId("spawn-harness-diagnostic")).toBeNull();
  await act(async () => second.resolve(startResponse("local:after-diagnostic")));
});

function refuseStartWithDiagnostic(): WireError {
  return new WireError("harness refused", -32014, {
    mutationOutcome: "notAccepted",
    diagnostic: HARNESS_DIAGNOSTIC,
    diagnosticText: "TEXT-MARKER",
  });
}

test("a refused start's diagnostic stays on the draft that started it", async () => {
  const user = setupUser();
  const fake = capableClient((f) => {
    f.on("thread/start", () => {
      throw refuseStartWithDiagnostic();
    });
  });
  window.history.pushState({}, "", "/new?dir=/tmp/diag-a");
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "draft a");
  await user.click(screen.getByTestId("spawn-submit"));
  await screen.findByTestId("spawn-harness-diagnostic");
  await visitSpawnURL("/new?dir=/tmp/diag-b");
  expect(screen.queryByTestId("spawn-harness-diagnostic")).toBeNull();
  await visitSpawnURL("/new?dir=/tmp/diag-a");
  expect(screen.getByTestId("spawn-harness-diagnostic")).toBeTruthy();
});

test("changing the harness or the host hides the start diagnostic", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const fake = capableClient((f) => {
    f.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    }));
    f.on("thread/start", () => {
      throw refuseStartWithDiagnostic();
    });
  });
  const cwd = "/tmp/diag-scope";
  window.history.pushState({}, "", `/new?dir=${cwd}`);
  const draft = selectSpawnDirectory(cwd);
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "scoped");
  await user.click(screen.getByTestId("spawn-submit"));
  await screen.findByTestId("spawn-harness-diagnostic");
  await act(async () => draft.fields.setState({ harness: acp.id }));
  expect(screen.queryByTestId("spawn-harness-diagnostic")).toBeNull();
  await act(async () => draft.fields.setState({ harness: "" }));
  expect(screen.getByTestId("spawn-harness-diagnostic")).toBeTruthy();
  await act(async () => draft.fields.setState({ source: "elsewhere" }));
  expect(screen.queryByTestId("spawn-harness-diagnostic")).toBeNull();
});

test("a start that fails after the person switched drafts lands on the draft that started it", async () => {
  const user = setupUser();
  const started = deferred<ThreadStartResponse>();
  const fake = capableClient((f) => f.on("thread/start", () => started.promise));
  window.history.pushState({}, "", "/new?dir=/tmp/diag-late-a");
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "late failure");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  await visitSpawnURL("/new?dir=/tmp/diag-late-b");
  await act(async () => started.reject(refuseStartWithDiagnostic()));
  expect(screen.queryByTestId("spawn-harness-diagnostic")).toBeNull();
  await visitSpawnURL("/new?dir=/tmp/diag-late-a");
  expect(screen.getByTestId("spawn-harness-diagnostic")).toBeTruthy();
});
