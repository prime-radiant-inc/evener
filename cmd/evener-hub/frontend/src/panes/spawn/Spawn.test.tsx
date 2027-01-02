import "../session/testing/editorGeometry";
import type { LaunchConfigResolved, LaunchOption } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, onTestFinished, test, vi } from "vitest";
import { stubViewportCapabilities } from "../../shell/appShellTestUtils";
import { chromeStore } from "../../shell/chromeStore";
import { paneFor } from "../../shell/paneRegistry";
import { connectionStore } from "../../stores/connection";
import { sessionSpawningOption } from "../../testing/launchOptionFixtures";
import Welcome from "../welcome/Welcome";
import "./index"; // registers the "spawn" pane type
import { applySpawnURL, reseedSpawnDirectory, spawnDraftsStore } from "./spawnDrafts";
import {
  accessRowTrigger,
  cwdRowTrigger,
  effortControl,
  expectNoStart,
  expectWorkingDir,
  fillPrompt,
  installSpawnTestHooks,
  LAST_WORKING_DIR_KEY,
  modelListScript,
  modelState,
  modelTrigger,
  modelValue,
  openWorkingDir,
  readyClient,
  renderSpawn,
  resolvesTo,
  settled,
  setupUser,
  setWorkingDir,
  startCalls,
  workingDir,
} from "./spawnTestUtils";

// The card's effort control and the Advanced Options schema field share the
// wording "Reasoning effort": with the panel open, AT and label automation
// must still resolve each control unambiguously, so the card's own label
// carries its surface ("Prompt reasoning effort").
test("the card effort control keeps a distinct accessible name with Advanced options open", async () => {
  const user = setupUser();
  const advancedOption: LaunchOption = {
    field: "reasoning_effort",
    wireField: "reasoningEffort",
    label: "Reasoning effort",
    group: "model",
    kind: "select",
    perLaunch: true,
    choices: [
      { value: "low", label: "low" },
      { value: "high", label: "high" },
    ],
  };
  renderSpawn(
    readyClient((f) => {
      f.on("evener/launch/schema", () => ({ options: [advancedOption] }));
    }),
  );
  await settled();

  await user.click(screen.getByText("Advanced"));

  expect(screen.getByLabelText("Prompt reasoning effort")).toBe(effortControl());
  expect(screen.getAllByLabelText(/reasoning effort/i)).toHaveLength(2);
});
installSpawnTestHooks();

test("the cold-start spawn pane carries the chord hints when no session is open", async () => {
  renderSpawn(readyClient());
  await settled();
  expect(screen.getByTestId("spawn-chord-hints")).toBeTruthy();
});

// --- the page's shape ------------------------------------------------------
//
// Prompt card first, taking the page's slack; the working-directory and
// access summaries beneath it; model and effort in the card's own control
// row; harness in Advanced options.

test("the desktop directory row announces the confirmed path", async () => {
  const user = setupUser();
  renderSpawn(readyClient());
  await settled();
  await setWorkingDir(user, "/tmp/project");
  expect(workingDir().textContent).toBe("/tmp/project");
  expect(screen.getByLabelText(/^Directory: \/tmp\/project/, { selector: "#spawn-cwd" })).toBeTruthy();
});

// The attach button, model trigger, and effort control are the composer's,
// in the composer's place - the card's own control row - rather than a fixed
// band at the foot of the viewport and bespoke rows in the settings list.
// jsdom renders the desktop and mobile layouts together (the split is
// CSS-only), so one render covers both. The mobile row order is the
// Treatment A list plus session-only Plugins. Model and effort live in the
// card, not in that row list.
test("the prompt card leads and the directory follows it; model and effort live in the card", async () => {
  renderSpawn(readyClient());
  await settled();

  const dir = workingDir();
  const card = screen.getByTestId("spawn-prompt-card");
  // The task is the page's first control and the directory summary comes
  // after it, in DOM order, so keyboard focus follows the same path.
  expect(card.compareDocumentPosition(dir) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

  const mobileConfig = screen.getByTestId("spawn-mobile-config");
  expect(
    [...mobileConfig.querySelectorAll<HTMLElement>("[data-testid='mobile-spawn-row']")].map((row) => row.dataset.label),
  ).toEqual(["Harness", "Working directory", "Branch", "Access mode", "Plugins"]);
});

// The two facts a session starts from sit in the same quiet-rows list as the
// Host and Plugins settings: the working directory is a row that opens the
// directory dialog, and access is a disclosure whose summary carries the
// current level.
test("the desktop settings list carries the working directory and access as quiet rows", async () => {
  const user = setupUser();
  const fake = readyClient((client) => {
    client.on("evener/launch/resolve", (params) => ({
      effective: { sandbox: (params as { launchOverrides?: { sandbox?: string } }).launchOverrides?.sandbox ?? "" },
      layers: {},
      provenance: {},
    }));
  });
  renderSpawn(fake);
  await settled();

  const cwdRow = screen.getByTestId("spawn-cwd-desktop");
  const pluginRow = screen.getByTestId("spawn-plugin-desktop");
  expect(cwdRow.parentElement).toBe(pluginRow.parentElement);
  expect(within(cwdRow.parentElement as HTMLElement).getByTestId("spawn-access-summary")).toBeTruthy();

  expect(workingDir().dataset.state).toBe("unset");
  await user.click(cwdRowTrigger());
  const picker = screen.getByRole("dialog");
  expect(within(picker).getByRole("textbox", { name: "Path" })).toBeTruthy();
  await user.click(within(picker).getByRole("button", { name: "Cancel" }));
  await setWorkingDir(user, "/tmp/rows");
  expect(workingDir().textContent).toBe("/tmp/rows");
  // The phone row reports the same resolved access the desktop summary does,
  // rather than falling back to the requested mode's "(default)".
  await waitFor(() => expect(screen.getByTestId("spawn-effective-access").dataset.state).toBe("ready"));
  const desktopAccess = screen.getByTestId("spawn-access-value").textContent ?? "";
  const mobileAccessRow = screen
    .getAllByTestId("mobile-spawn-row")
    .find((candidate) => candidate.dataset.label === "Access mode") as HTMLElement;
  expect(within(mobileAccessRow).getByTitle(desktopAccess).textContent).toBe(desktopAccess);

  await user.click(accessRowTrigger());
  await user.selectOptions(screen.getByLabelText("Access mode"), "read-only");
  await waitFor(() =>
    expect(screen.getByTestId("spawn-effective-access").getAttribute("data-sandbox")).toBe("read-only"),
  );
  expect(screen.getByTestId("spawn-access-value").textContent).not.toBe("");
});

test("Access prompts for a folder before a lookup and returns there when the directory is cleared", async () => {
  const user = setupUser();
  const resolve = deferred<LaunchConfigResolved>();
  const fake = readyClient((client) => {
    client.on("evener/launch/resolve", () => resolve.promise);
  });
  renderSpawn(fake);
  await settled();

  const access = () => screen.getByTestId("spawn-effective-access");
  const accessValue = () => screen.getByTestId("spawn-access-value").textContent ?? "";
  const mobileAccess = () => {
    const row = screen.getByTestId("spawn-mobile-config").querySelector('[data-label="Access mode"]');
    if (!(row instanceof HTMLElement)) throw new Error("missing access row");
    return row;
  };
  const resolveCalls = () => fake.calls.filter((call) => call.method === "evener/launch/resolve").length;

  // Before a folder is chosen no lookup runs, and Access asks for one.
  expect(access().dataset.state).toBe("no-directory");
  expect(access().hasAttribute("data-sandbox")).toBe(false);
  expect(access().hasAttribute("data-access")).toBe(false);
  expect(resolveCalls()).toBe(0);
  const promptValue = accessValue();
  expect(promptValue).not.toBe("");
  expect(within(mobileAccess()).getByTitle(promptValue).textContent).toBe(promptValue);

  // Choosing a folder holds the lookup state until it answers.
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(resolveCalls()).toBe(1));
  expect(access().dataset.state).toBe("pending");
  expect(access().hasAttribute("data-sandbox")).toBe(false);
  const pendingValue = accessValue();
  expect(pendingValue).not.toBe(promptValue);

  await act(async () => resolve.resolve({ effective: { sandbox: "read-only" }, layers: {}, provenance: {} }));
  await waitFor(() => expect(access().dataset.state).toBe("ready"));
  expect(access().getAttribute("data-sandbox")).toBe("read-only");
  expect(access().getAttribute("data-access")).toBe("read-only");
  const resolvedValue = accessValue();
  expect(resolvedValue).not.toBe(promptValue);
  expect(resolvedValue).not.toBe(pendingValue);
  expect(within(mobileAccess()).getByTitle(resolvedValue).textContent).toBe(resolvedValue);

  // Clearing the directory drops the resolved result and asks for a folder again.
  const draft = spawnDraftsStore.getState().current;
  if (!draft) throw new Error("missing spawn draft");
  await act(async () => {
    reseedSpawnDirectory(draft, "");
  });
  expect(access().dataset.state).toBe("no-directory");
  expect(access().hasAttribute("data-sandbox")).toBe(false);
  expect(access().hasAttribute("data-access")).toBe(false);
  expect(accessValue()).toBe(promptValue);
  expect(within(mobileAccess()).getByTitle(promptValue).textContent).toBe(promptValue);
  await act(async () => {
    vi.advanceTimersByTime(250);
  });
  expect(resolveCalls()).toBe(1);
});

// The card's trigger says what the Model field says: "(default)" while the
// hub's own default will do, the chosen id once someone picks one.
test("the card's model trigger reads (default) until a model is picked, then names it", async () => {
  const user = setupUser();
  renderSpawn(readyClient());
  await settled();

  expect(modelState()).toBe("default");

  await user.click(modelTrigger());
  const combo = await screen.findByRole("combobox", { name: "Model" });
  await user.clear(combo);
  await user.type(combo, "gpt-5");
  await user.click(await screen.findByText("openai/gpt-5"));

  await waitFor(() => expect(modelValue().textContent).toBe("openai/gpt-5"));
});

// A hub with no default to fall back on must not offer "(default)"
// anywhere, including on the card - the word reads exactly like Effort's own
// working default and invites a submit the daemon refuses.
test("the card's model trigger names the required choice when the hub has no default", async () => {
  const user = setupUser();
  renderSpawn(
    readyClient((f) => {
      f.on("evener/launch/resolve", resolvesTo({ model: "" }));
      f.on("model/list", () => ({ data: [] }));
    }),
  );
  await settled();
  await setWorkingDir(user, "/tmp/project");

  await waitFor(() => expect(modelState()).toBe("required"));
});

test("Spawn keeps one editorial heading without a duplicate scaffold header or subtitle", async () => {
  const user = setupUser();
  renderSpawn(readyClient());
  await settled();

  await fillPrompt(user, "typed mobile work");

  expect(chromeStore.getState().paneTitle).toBe("New session");
  const intro = screen.getByTestId("spawn-prompt-intro");
  expect(within(intro).getByRole("heading").textContent ?? "").not.toBe("");
  expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("typed mobile work");
});

test("the prompt placeholder does not repeat the heading", async () => {
  renderSpawn(readyClient());
  await settled();

  const prompt = screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement;
  const placeholder = prompt.dataset.placeholder ?? "";
  expect(placeholder).not.toBe("");
  const intro = screen.getByTestId("spawn-prompt-intro");
  for (const line of [...intro.children].map((child) => child.textContent ?? "")) {
    expect(line).not.toBe(placeholder);
  }
});

// Harness moves into Advanced options: most installs have exactly one, so a
// field whose answer is always "evener" shouldn't lead the page. It stays fully
// functional there - the switch still blanks a non-evener model (see the harness
// tests in spawnHarnessModels.test.ts for that rule's own coverage).
test("harness moved into Advanced options, and still works there", async () => {
  const user = setupUser();
  renderSpawn(readyClient());
  await settled();

  expect(screen.queryByLabelText("Harness")).toBeNull();
  await user.click(screen.getByText("Advanced"));
  const harness = screen.getByLabelText("Harness") as HTMLSelectElement;
  await user.selectOptions(harness, "external");
  expect(harness.value).toBe("external");
});

// The approved mobile Treatment A action band uses the direct user-facing
// action "Start". The page title remains the existing React identity.
test("the primary verb is Start, in the card's own corner, and the page is titled to match", async () => {
  renderSpawn(readyClient());
  await settled();

  const start = screen.getByTestId("spawn-submit");
  expect(start.textContent).toBe("");
  expect(start.getAttribute("aria-label")).toBe("Start");
  expect(chromeStore.getState().paneTitle).toBe("New session");
  // Inside the card, not in a detached actions strip below it.
  expect(screen.getByTestId("spawn-prompt-card").contains(start)).toBe(true);
  expect(screen.getByRole("button", { name: "Start" })).toBeTruthy();
});

test("the Advanced row summary reflects active overrides and Manager mode", async () => {
  const user = setupUser();
  const maxRoundsOption: LaunchOption = {
    field: "max_rounds",
    wireField: "maxRounds",
    label: "Max rounds",
    group: "general",
    kind: "integer",
    perLaunch: true,
  };
  renderSpawn(
    readyClient((f) => {
      f.on("evener/launch/schema", () => ({ options: [maxRoundsOption] }));
    }),
  );
  await settled();

  const initialSummary = screen.getByTestId("spawn-advanced-value").textContent ?? "";
  expect(initialSummary).not.toBe("");

  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const panel = screen.getByTestId("spawn-advanced-options");
  const managerRole = within(panel).getByTestId("spawn-manager-role");
  expect(within(managerRole).queryByRole("switch")).toBeNull();
  const choices = within(within(managerRole).getByRole("radiogroup")).getAllByRole("radio");
  expect(choices).toHaveLength(3);
  await user.click(choices[1] as HTMLElement);
  const allProjectsSummary = screen.getByTestId("spawn-advanced-value").textContent ?? "";
  expect(allProjectsSummary).not.toBe(initialSummary);
  await user.click(choices[2] as HTMLElement);
  const projectManagerSummary = screen.getByTestId("spawn-advanced-value").textContent ?? "";
  expect(projectManagerSummary).not.toBe(allProjectsSummary);

  await user.type(screen.getByLabelText("Max rounds"), "12");
  await waitFor(() => {
    const withOverride = screen.getByTestId("spawn-advanced-value").textContent ?? "";
    expect(withOverride).not.toBe(projectManagerSummary);
    expect(withOverride).not.toBe(allProjectsSummary);
    expect(withOverride).not.toBe(initialSummary);
  });
});

test("Manager starts Off and every choice updates both role flags in one draft update", async () => {
  const user = setupUser();
  renderSpawn(readyClient());
  await settled();
  const draft = spawnDraftsStore.getState().current;
  if (!draft) throw new Error("missing spawn draft");
  expect(draft.fields.getState()).toMatchObject({ manager: false, projectManager: false });
  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const panel = screen.getByTestId("spawn-advanced-options");
  const managerRole = within(panel).getByTestId("spawn-manager-role");
  expect(within(managerRole).queryByRole("switch")).toBeNull();
  const choices = within(within(managerRole).getByRole("radiogroup")).getAllByRole("radio");
  expect(choices).toHaveLength(3);
  const checked = () => choices.map((choice) => choice.getAttribute("aria-checked"));
  expect(checked()).toEqual(["true", "false", "false"]);

  const transitions: Array<{ manager: boolean; projectManager: boolean }> = [];
  const unsubscribe = draft.fields.subscribe((fields) => {
    transitions.push({ manager: fields.manager, projectManager: fields.projectManager });
  });
  try {
    await user.click(choices[1] as HTMLElement);
    expect(checked()).toEqual(["false", "true", "false"]);
    expect(draft.fields.getState()).toMatchObject({ manager: true, projectManager: false });

    await user.click(choices[2] as HTMLElement);
    expect(checked()).toEqual(["false", "false", "true"]);
    expect(draft.fields.getState()).toMatchObject({ manager: true, projectManager: true });

    await user.click(choices[0] as HTMLElement);
    expect(checked()).toEqual(["true", "false", "false"]);
    expect(draft.fields.getState()).toMatchObject({ manager: false, projectManager: false });
  } finally {
    unsubscribe();
  }
  expect(transitions).toEqual([
    { manager: true, projectManager: false },
    { manager: true, projectManager: true },
    { manager: false, projectManager: false },
  ]);
});

test("supported non-ACP harnesses keep Manager scope while ACP hides and clears it", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", label: "Reviewer", kind: "acp" };
  const fake = readyClient((f) =>
    f.on("evener/harnesses/list", () => ({
      data: [
        { id: "evener", label: "Evener", kind: "evener" },
        { id: "external", label: "External", kind: "external" },
        acp,
      ],
    })),
  );
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const panel = screen.getByTestId("spawn-advanced-options");
  const draft = spawnDraftsStore.getState().current;
  if (!draft) throw new Error("missing spawn draft");
  const select = document.querySelector<HTMLSelectElement>("#spawn-harness");
  if (!select) throw new Error("missing harness select");

  const chooseProjectManager = async () => {
    const managerRole = within(panel).getByTestId("spawn-manager-role");
    const radios = within(within(managerRole).getByRole("radiogroup")).getAllByRole("radio");
    expect(radios).toHaveLength(3);
    await user.click(radios[2] as HTMLElement);
    expect(draft.fields.getState()).toMatchObject({ manager: true, projectManager: true });
  };

  await chooseProjectManager();
  await user.selectOptions(select, "external");
  const externalManager = within(panel).getByTestId("spawn-manager-role");
  expect(within(externalManager).queryByRole("switch")).toBeNull();
  const externalRadios = within(within(externalManager).getByRole("radiogroup")).getAllByRole("radio");
  expect(externalRadios.map((radio) => radio.getAttribute("aria-checked"))).toEqual(["false", "false", "true"]);
  expect(draft.fields.getState()).toMatchObject({
    harness: "external",
    manager: true,
    projectManager: true,
  });

  await user.selectOptions(select, acp.id);
  expect(within(panel).queryByTestId("spawn-manager-role")).toBeNull();
  expect(within(panel).queryByRole("switch")).toBeNull();
  expect(within(panel).queryByRole("radiogroup")).toBeNull();
  expect(draft.fields.getState()).toMatchObject({ manager: false, projectManager: false });

  await user.selectOptions(select, "evener");
  const reopenedManager = within(panel).getByTestId("spawn-manager-role");
  const reopenedRadios = within(within(reopenedManager).getByRole("radiogroup")).getAllByRole("radio");
  expect(reopenedRadios.map((radio) => radio.getAttribute("aria-checked"))).toEqual(["true", "false", "false"]);
});

test("session spawning Default omits the override and explicit Off sends false on thread/start", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/session-spawning");
  const fake = readyClient((f) => f.on("evener/launch/schema", () => ({ options: [sessionSpawningOption] })));
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const select = await waitFor(() => {
    const control = document.querySelector<HTMLSelectElement>('[data-launch-field="sessionSpawning"] select');
    if (!control) throw new Error("session spawning control was not rendered");
    return control;
  });
  await user.selectOptions(select, "false");
  expect(spawnDraftsStore.getState().current?.fields.getState().advancedOverrides).toEqual({
    sessionSpawning: false,
  });
  await user.selectOptions(select, "(default)");
  expect(spawnDraftsStore.getState().current?.fields.getState().advancedOverrides).toEqual({});
  await user.selectOptions(select, "false");
  await fillPrompt(user, "spawn with an explicit session-spawning off choice");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    launchOverrides: { sessionSpawning: false },
  });
});

// Writing the prompt is what starting an agent IS, so the caret starts there
// rather than on whichever field happens to be first in the DOM.
test("the prompt field is focused on mount", async () => {
  renderSpawn(readyClient());
  await settled();
  expect(document.activeElement).toBe(screen.getByRole("textbox", { name: "Prompt" }));
});

// An unfocused spawn pane (a background tab) must never yank keyboard focus,
// and mobile must never pop the on-screen keyboard on load.
test("an unfocused pane never focuses the prompt field on mount", async () => {
  renderSpawn(readyClient(), false);
  await settled();
  expect(document.activeElement).not.toBe(screen.getByRole("textbox", { name: "Prompt" }));
});

// Both portrait phones and wide landscape phones (past the 899px breakpoint)
// have coarse pointers: mount autofocus follows primary pointer capability so
// neither pops the on-screen keyboard on load.
test.each([
  { label: "mobile", capabilities: { mobile: true, fineHover: false } },
  { label: "a wide landscape phone", capabilities: { mobile: false, fineHover: false } },
])("a focused pane never focuses the prompt field on mount on $label", async ({ capabilities }) => {
  stubViewportCapabilities(capabilities);
  renderSpawn(readyClient());
  await settled();
  expect(document.activeElement).not.toBe(screen.getByRole("textbox", { name: "Prompt" }));
});

test("on Android, the prompt card's attach offers the picker and the camera", async () => {
  const platform = vi
    .spyOn(navigator, "userAgent", "get")
    .mockReturnValue("Mozilla/5.0 (Linux; Android 15; Pixel 9) Chrome/141.0 Mobile");
  onTestFinished(() => platform.mockRestore());
  renderSpawn(readyClient());
  await settled();
  const input = document.querySelector('input[type="file"]') as HTMLInputElement;
  const captures: (string | null)[] = [];
  vi.spyOn(input, "click").mockImplementation(() => {
    captures.push(input.getAttribute("capture"));
  });
  const trigger = within(screen.getByTestId("spawn-attach")).getByRole("button");
  fireEvent.click(trigger);
  const count = screen.getAllByRole("menuitem").length;
  for (let index = 0; index < count; index += 1) {
    if (index > 0) fireEvent.click(trigger);
    fireEvent.click(screen.getAllByRole("menuitem")[index] as HTMLElement);
  }
  expect(captures).toHaveLength(3);
  expect(captures.filter((capture) => capture !== null)).toHaveLength(1);
});

// Runs after the Android case on purpose: a platform stubbed for one test must
// not reach the next.
test("the prompt card's attach opens the picker directly where the browser's picker has a camera", async () => {
  renderSpawn(readyClient());
  await settled();
  const input = document.querySelector('input[type="file"]') as HTMLInputElement;
  const clickSpy = vi.spyOn(input, "click").mockImplementation(() => {});
  fireEvent.click(screen.getByTestId("spawn-attach"));
  expect(screen.queryByRole("menu")).toBeNull();
  expect(clickSpy).toHaveBeenCalledTimes(1);
  expect(input.hasAttribute("capture")).toBe(false);
});

// --- branch: a read-only HEAD readout on the directory row -----------------

test("branch renders as a suffix on the directory row, not as an editable peer field", async () => {
  // The readout's only source is the chosen directory's HEAD, so a working
  // directory has to exist before there is a branch to show - an empty cwd
  // correctly renders nothing. ?dir= is how every other test here seeds one.
  window.history.pushState({}, "", "/new?dir=%2Fhome%2Fme%2Fapp");
  renderSpawn(readyClient());
  await settled();

  await waitFor(() => expect(screen.getByTestId("spawn-branch").textContent).toContain("main"));
  // The branch sits inside the picker button, so the button's own accessible
  // name has to carry it too.
  expect(screen.getByLabelText(/^Directory: \/home\/me\/app, branch main/, { selector: "#spawn-cwd" })).toBeTruthy();
  // Not a text box: it is a readout of the directory's HEAD.
  expect(screen.queryByLabelText("Branch")).toBeNull();
  expect(screen.getByTestId("spawn-branch").querySelector("input")).toBeNull();
});

test("the branch readout is absent when the working directory has no resolvable HEAD", async () => {
  localStorage.setItem("evener-hub.spawn-defaults.global.working_dir", "/tmp/plain");
  renderSpawn(
    readyClient((fake) => {
      fake.on("evener/git/head", () => {
        throw new Error("git head unavailable");
      });
    }),
  );
  await settled();

  await waitFor(() => expectWorkingDir("/tmp/plain"));
  expect(screen.queryByTestId("spawn-branch")).toBeNull();
});

test("Access mode is its own quiet row, not a field inside Advanced options", async () => {
  const user = setupUser();
  renderSpawn(readyClient());
  await settled();

  expect(screen.queryByLabelText("Access mode")).toBeNull();
  await user.click(screen.getByText("Advanced"));
  expect(within(screen.getByTestId("spawn-advanced-options")).queryByLabelText("Access mode")).toBeNull();
  await user.click(accessRowTrigger());
  expect(screen.getByLabelText("Access mode")).toBeTruthy();
});

test("a full submit sends the cwd, prompt, and access-mode sandbox, then routes to /s/{ref}", async () => {
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "do the thing");
  await setWorkingDir(user, "/tmp/project");
  await user.click(accessRowTrigger());
  await user.selectOptions(screen.getByLabelText("Access mode"), "Read-only");
  await user.click(screen.getByTestId("spawn-submit"));

  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  const start = fake.calls.find((c) => c.method === "thread/start");
  expect(start?.params).toMatchObject({
    cwd: "/tmp/project",
    input: [{ type: "text", text: "do the thing" }],
    launchOverrides: { sandbox: "read-only" },
  });
  // Sticky defaults persist the working dir globally on submit.
  expect(localStorage.getItem("evener-hub.spawn-defaults.global.working_dir")).toBe("/tmp/project");
});

// A blank prompt starts a DORMANT session, exactly as the placeholder
// promises. The daemon honours it: hubThreadStart calls StartTurn only when
// len(params.Input) > 0 (cmd/evener-hub/app_threadlifecycle.go), and buildInput
// drops a blank prompt, so the wire carries input: [] - the session is created
// and no turn is started.
test("an empty prompt starts a dormant session rather than erroring", async () => {
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await settled();

  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByTestId("spawn-submit"));

  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  const start = fake.calls.find((c) => c.method === "thread/start");
  expect(start?.params).toMatchObject({ cwd: "/tmp/project", input: [] });
  expect(screen.queryByText(/prompt is empty/i)).toBeNull();
});

// Whitespace is a blank prompt: buildInput keeps the text item only when it is
// non-empty AFTER trimming, so "   " takes the same dormant path rather than
// starting a turn that says nothing.
test("a whitespace-only prompt starts a dormant session too", async () => {
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "   ");
  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByTestId("spawn-submit"));

  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  const start = fake.calls.find((c) => c.method === "thread/start");
  expect(start?.params).toMatchObject({ input: [] });
});

test("loads sticky defaults from localStorage on mount", async () => {
  const user = setupUser();
  localStorage.setItem("evener-hub.spawn-defaults.global.working_dir", "/saved/project");
  localStorage.setItem("evener-hub.spawn-defaults./saved/project", JSON.stringify({ access_mode: "workspace-write" }));
  renderSpawn(readyClient());
  await settled();

  await waitFor(() => expectWorkingDir("/saved/project"));
  await user.click(accessRowTrigger());
  expect((screen.getByLabelText("Access mode") as HTMLSelectElement).value).toBe("workspace-write");
});

test("Welcome preserves URL-prefilled setup fields when routing to Spawn", async () => {
  window.history.pushState({}, "", "/?dir=%2Fhome%2Fme%2Fapp&prompt=fix%20it#setup");
  const client = readyClient((fake) => {
    fake.on("evener/instance/list", () => ({ instances: [], availableProviders: [] }));
  });
  connectionStore.getState().connect(client);
  const welcome = render(<Welcome params={{}} paneId="welcome" focused={true} />);
  await waitFor(() => expect(window.location.pathname).toBe("/new"));
  welcome.unmount();
  renderSpawn(client);
  await settled();
  await waitFor(() =>
    expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("fix it"),
  );
  expectWorkingDir("/home/me/app");
  expect(window.location.hash).toBe("#setup");
});

test("prefills the prompt and working dir from ?dir=/?prompt=", async () => {
  window.history.pushState({}, "", "/new?dir=%2Fhome%2Fme%2Fapp&prompt=fix%20it");
  renderSpawn(readyClient());
  await settled();

  await waitFor(() =>
    expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("fix it"),
  );
  expectWorkingDir("/home/me/app");
});

// The spawn pane is a dockview singleton (index.tsx), so a second
// /new?dir=<encoded> navigation while it's already open (and mounted) never
// remounts it - the singleton refocus just updates workspace.ts's
// focusedPaneId, it doesn't tear down and recreate Spawn's own React tree.
// The mount-only prefill effect (readUrlPrefill in a []-deps useEffect) then
// never reruns, so the second dir prefill is silently dropped. The test
// observes what Spawn.tsx itself can observe: window.location.search changes
// and the SAME instance receives the routing.ts navigate() signal
// (pushState + a synthetic "popstate", exactly as AppShell's own listener
// and project.tsx's useQueryCwd precedent both key off) with no unmount in
// between.
test("A second ?dir= navigation while already mounted still prefills the working dir", async () => {
  window.history.pushState({}, "", "/new?dir=%2Fhome%2Fme%2Fapp");
  renderSpawn(readyClient());
  await settled();
  await waitFor(() => expectWorkingDir("/home/me/app"));

  act(() => {
    window.history.pushState({}, "", "/new?dir=%2Fhome%2Fother");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });

  await waitFor(() => expectWorkingDir("/home/other"));
  await settled();
});

// Same defect class as the ?dir= case above - readUrlPrefill's ?prompt= entry
// goes through the identical mount-only effect, so a repeat "Spawn with
// prompt" palette command (shell/palette/commands.ts's own /new?prompt= nav)
// while the pane is already open must refill the prompt too.
test("A second ?prompt= navigation while already mounted still prefills the prompt", async () => {
  window.history.pushState({}, "", "/new?prompt=first");
  renderSpawn(readyClient(), true, { connectStore: false });
  await waitFor(() =>
    expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("first"),
  );

  act(() => {
    window.history.pushState({}, "", "/new?prompt=second");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });

  await waitFor(() =>
    expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("second"),
  );
});

// Guards against a naive fix that unconditionally re-applies BOTH fields on
// every popstate: a navigation that carries neither param (e.g. some other
// in-app nav, then back to a plain /new) must never clobber values already
// typed into the form - readUrlPrefill's own "absent param -> no entry"
// contract (urlPrefill.test.ts) has to keep holding on every later
// navigation, not just the first mount.
test("A navigation with no ?dir=/?prompt= at all leaves already-typed values untouched", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=%2Fhome%2Fme%2Fapp");
  renderSpawn(readyClient(), true, { connectStore: false });
  await waitFor(() => expectWorkingDir("/home/me/app"));
  await fillPrompt(user, "typed by hand");

  act(() => {
    window.history.pushState({}, "", "/new");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });

  expectWorkingDir("/home/me/app");
  expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("typed by hand");
});

test("only confirming a directory updates the launch defaults", async () => {
  const user = setupUser();
  renderSpawn(readyClient((f) => f.on("evener/paths/complete", () => ({ data: ["/tmp/project/src"] }))));
  await settled();
  await user.click(openWorkingDir());
  await user.click(await screen.findByRole("button", { name: "Open /tmp/project/src" }));
  expect(localStorage.getItem(LAST_WORKING_DIR_KEY)).toBeNull();
  const confirm = screen.getByRole("button", { name: "Use this folder" });
  await waitFor(() => expect((confirm as HTMLButtonElement).disabled).toBe(false));
  await user.click(confirm);
  expect(localStorage.getItem(LAST_WORKING_DIR_KEY)).toBe("/tmp/project/src");
});

test("Escape discards directory browsing while preserving the prompt and launch directory", async () => {
  const user = setupUser();
  localStorage.setItem(LAST_WORKING_DIR_KEY, "/home/me/lastone");
  window.history.pushState({}, "", "/new?dir=%2Ftmp%2Fproject");
  const fake = readyClient((f) => f.on("evener/paths/complete", () => ({ data: ["/tmp/project/src"] })));
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "my important draft text");
  await user.click(openWorkingDir());
  await user.click(await screen.findByRole("button", { name: "Open /tmp/project/src" }));
  const pathname = window.location.pathname;
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog", { name: "Choose directory" })).toBeNull();
  expectNoStart(fake);
  expect(window.location.pathname).toBe(pathname);
  expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe(
    "my important draft text",
  );
  expectWorkingDir("/tmp/project");
  // Dismissal is not confirmation: the browse history keeps the last folder
  // the user actually picked, not the prefilled path the cancelled panel held.
  expect(localStorage.getItem(LAST_WORKING_DIR_KEY)).toBe("/home/me/lastone");
});

// The read side of that same global: with no ?dir= prefill and no
// per-project blob the field is empty, and the panel opens on the last
// directory a session was launched in rather than on $HOME.
test("the browse panel opens on the stamped last-working-directory global", async () => {
  const user = setupUser();
  localStorage.setItem(LAST_WORKING_DIR_KEY, "/home/me/lastone");
  const complete = vi.fn((_params: { prefix: string }) => ({ data: ["/home/me/lastone/src"] }));
  renderSpawn(readyClient((f) => f.on("evener/paths/complete", complete)));
  await settled();
  // Nothing else may have seeded the field: the fallback is only consulted
  // when the value is empty, and an empty field shows its placeholder.
  expect(workingDir().dataset.state).toBe("unset");

  await user.click(openWorkingDir());
  await screen.findByRole("textbox", { name: "Path" });

  await waitFor(() => expect(complete.mock.calls.map(([params]) => params.prefix)).toContain("/home/me/lastone/"));
});

// Both list RPCs behind the working-directory field return a Go slice, which
// marshals as JSON null rather than [] when it is empty - a hub with no
// remembered projects, or a directory with no children, answers `null`. The
// panel must survive that payload on mount instead of reading .length of null.
test("survives a null data payload from either list RPC", async () => {
  const user = setupUser();
  const nulled = { data: null as unknown as string[] };
  renderSpawn(
    readyClient((f) => {
      f.on("evener/projects/recent", () => nulled);
      f.on("evener/paths/complete", () => nulled);
    }),
  );
  await settled();

  await user.click(openWorkingDir());

  // The panel is up, listing nothing, rather than having thrown its tree away.
  expect(await screen.findByRole("textbox", { name: "Path" })).toBeTruthy();
  await waitFor(() => {
    const folders = document.querySelector('section[aria-label="Folders"]');
    if (folders === null) throw new Error("Folders region missing");
    expect(folders.querySelector('[role="status"][data-state="empty"]')).not.toBeNull();
    expect(folders.querySelector('[data-testid="empty-state"]')).not.toBeNull();
  });
});

test("offers to create a missing directory, then creates it and spawns", async () => {
  const user = setupUser();
  const fake = readyClient((f) => {
    f.on("evener/path/validate", () => ({
      path: "/tmp/new",
      valid: false,
      error: "stat /tmp/new: no such file or directory",
    }));
    f.on("evener/dirs/create", () => ({ path: "/tmp/new", created: true }));
  });
  window.history.pushState({}, "", "/new?dir=/tmp/new");
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "go");
  await user.click(screen.getByTestId("spawn-submit"));

  fireEvent.click(await screen.findByRole("button", { name: "Create & start" }));

  await waitFor(() =>
    expect(fake.calls).toContainEqual({ method: "evener/dirs/create", params: { path: "/tmp/new" } }),
  );
  await waitFor(() => expect(fake.calls.some((c) => c.method === "thread/start")).toBe(true));
  // doSpawn's busy reset is shared by both callers - handleCreateConfirm's
  // success path re-enables the button the same way handleSpawn's does.
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false));
});

test("aborts with the validator message for a non-fixable working dir, then a corrected retry actually spawns", async () => {
  const user = setupUser();
  let dirIsValid = false;
  const fake = readyClient((f) => {
    f.on("evener/path/validate", () =>
      dirIsValid
        ? { path: "/tmp/project", valid: true }
        : { path: "/etc/hosts", valid: false, error: "path is not a directory" },
    );
  });
  window.history.pushState({}, "", "/new?dir=/etc/hosts");
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "go");
  await user.click(screen.getByTestId("spawn-submit"));

  expect(await screen.findByText("path is not a directory")).toBeTruthy();
  expectNoStart(fake);
  // Failure paths reset busy too, so the button stays usable while the user
  // corrects the path and retries.
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false);

  // The VISUAL state resetting is not proof the guard of
  // record (busyRef) released too - only an actual second spawn proves that.
  dirIsValid = true;
  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByTestId("spawn-submit"));

  await waitFor(() => expect(startCalls(fake)).toHaveLength(1));
});

// The evener/path/validate response for an empty working directory mirrors
// the real daemon: fspaths.ValidateLaunchPath rejects an empty (or
// all-whitespace) path unconditionally, before it even looks at `kind`
// (cmd/evener-hub/internal/fspaths/app_paths.go:150-154), with the literal
// string "path is required" - one of preflightDir's own NON_FIXABLE_REASONS.
// Given that response, the click above aborts exactly like the non-fixable
// case one test up: visibly, via a toast, with zero thread/start calls.
// Every other spawn test either sets a working directory first, or leans on
// readyClient()'s validate stub, which (unlike the real daemon) answers
// "valid" for any path including "".
test("Spawn with the working directory left at its placeholder aborts visibly, not silently", async () => {
  // The pathname assertion below names the suite's default route literally, so
  // the test sets that starting state explicitly; a validation abort never
  // reaches navigation on any route.
  window.history.pushState({}, "", "/");
  const user = setupUser();
  const fake = readyClient((f) => {
    // path: "" is the real wire shape too - ValidateLaunchPath's early
    // return leaves the Go struct's Path field at its zero value.
    f.on("evener/path/validate", () => ({ path: "", valid: false, error: "path is required" }));
  });
  renderSpawn(fake);
  await settled();

  await fillPrompt(user, "say hello");
  const button = screen.getByTestId("spawn-submit") as HTMLButtonElement;
  // The button is enabled, no aria-disabled, and the working-directory control
  // still shows its placeholder.
  expect(button.disabled).toBe(false);
  expect(button.getAttribute("aria-disabled")).toBeNull();
  expect(workingDir().dataset.state).toBe("unset");

  await user.click(button);

  expect(await screen.findByText("path is required")).toBeTruthy();
  expectNoStart(fake);
  expect(window.location.pathname).toBe("/");
  // Released, not stuck disabled/"Spawning…".
  expect(button.disabled).toBe(false);
});

test("a ?host= prefill seeds the draft's launch host (the rail's project-copy spawn carries it)", () => {
  window.history.replaceState({}, "", "/new?dir=/repo/x&host=devbox");
  applySpawnURL();
  const draft = spawnDraftsStore.getState().current;
  expect(draft?.fields.getState().source).toBe("devbox");
  window.history.replaceState({}, "", "/");
});

test("a ?host=local prefill overrides the draft's last-chosen host for the same directory", () => {
  window.history.replaceState({}, "", "/new?dir=/repo/x&host=devbox");
  applySpawnURL();
  expect(spawnDraftsStore.getState().current?.fields.getState().source).toBe("devbox");
  // The same project's local copy launches with the same cwd; the prefill
  // must retarget the draft, not leave the remote host sticky.
  window.history.replaceState({}, "", "/new?dir=/repo/x&host=local");
  applySpawnURL();
  expect(spawnDraftsStore.getState().current?.fields.getState().source).toBe("local");
  window.history.replaceState({}, "", "/");
});

test("an open launch picker adopts a provider-file repair notification", async () => {
  const user = setupUser();
  const fake = readyClient();
  renderSpawn(fake);
  await settled();
  await user.click(modelTrigger());
  const combo = await screen.findByRole("combobox", { name: "Model" });
  await user.clear(combo);
  await user.type(combo, "repaired-model");
  expect(screen.queryByText("work/repaired-model")).toBeNull();
  modelListScript.override = [
    { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "anthropic/claude-sonnet-4-5" },
    { provider: "work", model: "repaired-model", displayName: "work/repaired-model" },
  ];
  act(() => fake.emitNotification({ method: "evener/auth/updated", params: {} }));
  await screen.findByText("work/repaired-model");
});

test("registers the spawn pane as a titled singleton", () => {
  const pane = paneFor("spawn");
  expect(pane.id).toBe("spawn");
  expect(pane.singleton).toBe(true);
  expect(pane.title({}, {})).not.toBe("");
});
