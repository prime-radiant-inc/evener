import type {
  LaunchConfigResolved,
  ModelListResponse,
  ThreadStartParams,
  ThreadStartResponse,
} from "@evener/appwire-client";
import { MAX_ATTACHMENTS } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import { expect, onTestFinished, test, vi } from "vitest";
import { ClientProvider } from "../../shell/clientContext";
import * as AttachmentHydration from "../../stores/attachmentHydration";
import { connectionStore } from "../../stores/connection";
import { credentialsStore } from "../../stores/credentials";
import { Toast } from "../../widgets";
import { getToasts } from "../../widgets/toast/store";
import { removeAttachmentsByStagedId } from "../session/composer/attachments/useAttachments";
import { insertEditorTextAt, selectEditorText } from "../session/testing/editor";
import Spawn from "./Spawn";
import {
  accessRowTrigger,
  completionDraft,
  completionNavigate,
  effortControl,
  effortOptionValues,
  expectWorkingDir,
  fillPrompt,
  installCanvasStubs,
  installSpawnTestHooks,
  LAST_WORKING_DIR_KEY,
  modelListRequests,
  modelState,
  modelTrigger,
  modelValue,
  pastePngInto,
  pickModel,
  promptField,
  readyClient,
  renderSpawn,
  settled,
  setupUser,
  setWorkingDir,
  slashOptions,
  startResponse,
  visitSpawnURL,
} from "./spawnTestUtils";

test("draft survives unmount and bare /new return before any successful start", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
  const client = readyClient();
  const mounted = renderSpawn(client);
  await settled();
  await fillPrompt(user, "draft-a-sentinel");
  fireEvent.change(effortControl(), { target: { value: "high" } });
  mounted.unmount();
  await visitSpawnURL("/settings");
  await visitSpawnURL("/new");
  renderSpawn(client);
  await settled();
  expectWorkingDir("/tmp/draft-a");
  expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("draft-a-sentinel");
  expect((effortControl() as HTMLSelectElement).value).toBe("high");
  expect(localStorage.getItem(LAST_WORKING_DIR_KEY)).toBeNull();
});

test("project navigation isolates drafts and ignores non-new URL prefill", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
  renderSpawn(readyClient());
  await settled();
  await fillPrompt(user, "draft-a-sentinel");
  fireEvent.change(effortControl(), { target: { value: "high" } });
  await visitSpawnURL("/settings?dir=/tmp/foreign&prompt=foreign");
  expectWorkingDir("/tmp/draft-a");
  expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("draft-a-sentinel");
  await visitSpawnURL("/new?dir=/tmp/draft-b");
  expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("");
  await fillPrompt(user, "draft-b-sentinel");
  await visitSpawnURL("/new?dir=/tmp/draft-a");
  expect((screen.getByRole("textbox", { name: "Prompt" }) as HTMLDivElement).textContent).toBe("draft-a-sentinel");
  expect((effortControl() as HTMLSelectElement).value).toBe("high");
});

test("re-entering the same /new URL after leaving /new re-applies its explicit prefill", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/reentry-a");
  const client = readyClient();
  const mounted = renderSpawn(client);
  await settled();
  await fillPrompt(user, "sentinel-a");
  // The picker switches drafts without touching the URL, so the prefill
  // marker still names this same URL.
  await setWorkingDir(user, "/tmp/reentry-b");
  await fillPrompt(user, "sentinel-b");
  expectWorkingDir("/tmp/reentry-b");
  expect(window.location.search).toBe("?dir=/tmp/reentry-a");
  // Leaving /new can unmount the pane (mobile StackHost mounts only the
  // active route). Returning to the identical explicit URL is a fresh
  // request: it selects draft A again, and B's draft persists in the map.
  mounted.unmount();
  await visitSpawnURL("/settings");
  await visitSpawnURL("/new?dir=/tmp/reentry-a");
  renderSpawn(client);
  await settled();
  expectWorkingDir("/tmp/reentry-a");
  expect(promptField().textContent).toBe("sentinel-a");
  expect(completionDraft("/tmp/reentry-b").fields.getState().prompt).toBe("sentinel-b");
});

test("remounting the same /new URL without leaving /new keeps the picker-selected draft", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/reentry-a");
  const client = readyClient();
  const mounted = renderSpawn(client);
  await settled();
  await setWorkingDir(user, "/tmp/reentry-b");
  await fillPrompt(user, "sentinel-b");
  expectWorkingDir("/tmp/reentry-b");
  // A remount with no intervening departure must not clobber the current
  // draft back to the URL's prefill directory.
  mounted.unmount();
  renderSpawn(client);
  await settled();
  expectWorkingDir("/tmp/reentry-b");
  expect(promptField().textContent).toBe("sentinel-b");
});

// Removing the launch's view-ownership check must break these, even when
// picker changes leave the URL unchanged or the user returns to the same view.
test.each(["unchanged", "picker", "picker return", "away", "route return", "remount", "focus return"])(
  "completion ownership: %s while thread/start is pending",
  async (scenario) => {
    const user = setupUser();
    window.history.pushState({}, "", "/new?dir=/tmp/completion-a");
    const started = deferred<ThreadStartResponse>();
    const fake = readyClient((f) => f.on("thread/start", () => started.promise));
    const mounted = renderSpawn(fake);
    await fillPrompt(user, "submitted-a");
    await user.click(screen.getByTestId("spawn-submit"));
    await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
    const origin = completionDraft("/tmp/completion-a");
    if (scenario.startsWith("picker")) {
      await setWorkingDir(user, "/tmp/completion-b");
      await fillPrompt(user, "unsent-b");
      expect(window.location.search).toBe("?dir=/tmp/completion-a");
      if (scenario === "picker return") await setWorkingDir(user, "/tmp/completion-a");
    } else if (scenario === "away" || scenario === "route return") {
      await completionNavigate("/settings");
      if (scenario === "route return") await completionNavigate("/new?dir=/tmp/completion-a");
    } else if (scenario === "remount") {
      mounted.unmount();
      await completionNavigate("/settings");
      await completionNavigate("/new?dir=/tmp/completion-a");
      renderSpawn(fake);
    } else if (scenario === "focus return") {
      for (const focused of [false, true]) {
        mounted.rerender(
          <ClientProvider client={fake}>
            <Spawn params={{}} paneId="spawn-1" focused={focused} />
            <Toast />
          </ClientProvider>,
        );
      }
    }
    await act(async () => started.resolve(startResponse("local:completion-a")));
    await waitFor(() => expect(origin.fields.getState().busy).toBe(false));
    expect(origin.fields.getState().prompt).toBe("");
    expect(origin.fields.getState().busyStartedAt).toBeNull();
    expect(origin.busyRef.current).toBe(false);
    if (scenario.startsWith("picker"))
      expect(completionDraft("/tmp/completion-b").fields.getState().prompt).toBe("unsent-b");
    expect(window.location.pathname).toBe(
      scenario === "unchanged" ? "/s/local%3Acompletion-a" : scenario === "away" ? "/settings" : "/new",
    );
  },
);

test.each(["A first", "B first"])("completion ownership: concurrent launches finish %s", async (order) => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/completion-a");
  const startA = deferred<ThreadStartResponse>();
  const startB = deferred<ThreadStartResponse>();
  const fake = readyClient((f) =>
    f.on("thread/start", ({ cwd }) => (cwd === "/tmp/completion-a" ? startA.promise : startB.promise)),
  );
  renderSpawn(fake);
  await fillPrompt(user, "submitted-a");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  await setWorkingDir(user, "/tmp/completion-b");
  await fillPrompt(user, "submitted-b");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(2));
  expect(fake.calls.filter((call) => call.method === "thread/start").map((call) => call.params)).toMatchObject([
    { cwd: "/tmp/completion-a", input: [{ type: "text", text: "submitted-a" }] },
    { cwd: "/tmp/completion-b", input: [{ type: "text", text: "submitted-b" }] },
  ]);
  if (order === "A first") {
    await act(async () => startA.resolve(startResponse("local:completion-a")));
    expect(window.location.pathname).toBe("/new");
    expect(promptField().textContent).toBe("submitted-b");
    await act(async () => startB.resolve(startResponse("local:completion-b")));
  } else {
    await act(async () => startB.resolve(startResponse("local:completion-b")));
    expect(window.location.pathname).toBe("/s/local%3Acompletion-b");
    await act(async () => startA.resolve(startResponse("local:completion-a")));
  }
  expect(window.location.pathname).toBe("/s/local%3Acompletion-b");
  for (const cwd of ["/tmp/completion-a", "/tmp/completion-b"]) {
    expect(completionDraft(cwd).fields.getState()).toMatchObject({ prompt: "", busy: false, busyStartedAt: null });
  }
});

// Stamping only in doSpawn would incorrectly regain authority after these awaits.
test.each(["preflight", "create confirmation"])(
  "completion ownership: departure during %s cannot reacquire navigation on return",
  async (boundary) => {
    const user = setupUser();
    window.history.pushState({}, "", "/new?dir=/tmp/completion-a");
    const validation = deferred<{ path: string; valid: boolean }>();
    const creation = deferred<{ path: string; created: boolean }>();
    const fake = readyClient((f) => {
      f.on("evener/path/validate", () =>
        boundary === "preflight" ? validation.promise : { path: "/tmp/completion-a", valid: false },
      );
      f.on("evener/dirs/create", () => creation.promise);
    });
    renderSpawn(fake);
    await fillPrompt(user, "submitted-a");
    await user.click(screen.getByTestId("spawn-submit"));
    if (boundary === "create confirmation")
      await user.click(await screen.findByRole("button", { name: "Create & start" }));
    await waitFor(() =>
      expect(
        fake.calls.some(
          (call) => call.method === (boundary === "preflight" ? "evener/path/validate" : "evener/dirs/create"),
        ),
      ).toBe(true),
    );
    await completionNavigate("/settings");
    await completionNavigate("/new?dir=/tmp/completion-a");
    await act(async () => {
      if (boundary === "preflight") validation.resolve({ path: "/tmp/completion-a", valid: true });
      else creation.resolve({ path: "/tmp/completion-a", created: true });
    });
    await waitFor(() => expect(completionDraft("/tmp/completion-a").fields.getState().busy).toBe(false));
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
      cwd: "/tmp/completion-a",
      input: [{ type: "text", text: "submitted-a" }],
    });
    expect(promptField().textContent).toBe("");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(window.location.pathname).toBe("/new");
  },
);

test("completion ownership: late missing-directory preflight cannot open a dialog over settings", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/completion-a");
  const validation = deferred<{ path: string; valid: boolean }>();
  const fake = readyClient((f) => f.on("evener/path/validate", () => validation.promise));
  renderSpawn(fake);
  await fillPrompt(user, "submitted-a");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/path/validate")).toBe(true));
  await completionNavigate("/settings");
  await act(async () => validation.resolve({ path: "/tmp/completion-a", valid: false }));
  expect(completionDraft("/tmp/completion-a").fields.getState()).toMatchObject({
    busy: false,
    createDialogPath: "/tmp/completion-a",
    prompt: "submitted-a",
  });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(window.location.pathname).toBe("/settings");
  await completionNavigate("/new");
  await user.click(await screen.findByRole("button", { name: "Create & start" }));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
});

test("completion ownership: a query-only navigation retires a pending launch's claim to the view", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/completion-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await fillPrompt(user, "submitted-a");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  // Same draft, same pathname: only the query changes. The user's newest
  // navigation still wins over the older in-flight launch.
  await completionNavigate("/new?dir=/tmp/completion-a&prompt=updated");
  await act(async () => started.resolve(startResponse("local:completion-a")));
  await waitFor(() => expect(completionDraft("/tmp/completion-a").fields.getState().busy).toBe(false));
  expect(window.location.pathname).toBe("/new");
  expect(window.location.search).toBe("?dir=/tmp/completion-a&prompt=updated");
});

test("completion menu ownership: a remounted prompt's cleared snapshot retires its menu", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/completion-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => {
    f.on("thread/start", () => started.promise);
    f.on("evener/spawn/slashCatalog", () => ({ commands: [{ name: "review", description: "Review" }], skills: [] }));
  });
  const mounted = renderSpawn(fake, true, { connectStore: false });
  await user.type(promptField(), "/re");
  await screen.findByTestId("composer-slash-menu");
  await user.keyboard("{Meta>}{Enter}{/Meta}");
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  mounted.unmount();
  renderSpawn(fake, true, { connectStore: false });
  await screen.findByTestId("composer-slash-menu");
  await act(async () => started.resolve(startResponse("local:completion-a")));
  expect(promptField().textContent).toBe("");
  expect(screen.queryByTestId("composer-slash-menu")).toBeNull();
  expect(window.location.pathname).toBe("/new");
});

test.each(["unchanged", "newer prompt", "other draft"])("completion menu ownership: %s", async (scenario) => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/completion-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => {
    f.on("thread/start", () => started.promise);
    f.on("evener/spawn/slashCatalog", () => ({ commands: [{ name: "review", description: "Review" }], skills: [] }));
  });
  renderSpawn(fake);
  await user.type(promptField(), "/re");
  await screen.findByTestId("composer-slash-menu");
  await user.keyboard("{Meta>}{Enter}{/Meta}");
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  if (scenario === "other draft") await setWorkingDir(user, "/tmp/completion-b");
  if (scenario !== "unchanged") {
    await user.clear(promptField());
    await user.type(promptField(), "/rev");
    await screen.findByTestId("composer-slash-menu");
  }
  await act(async () => started.resolve(startResponse("local:completion-a")));
  await waitFor(() => expect(completionDraft("/tmp/completion-a").fields.getState().busy).toBe(false));
  expect(promptField().textContent).toBe(scenario === "unchanged" ? "" : "/rev");
  if (scenario === "unchanged") expect(screen.queryByTestId("composer-slash-menu")).toBeNull();
  else {
    expect(screen.queryByTestId("composer-slash-menu")).not.toBeNull();
    expect(document.activeElement).toBe(promptField());
    expect(slashOptions().map((option) => option.textContent)).toContainEqual(expect.stringContaining("/review"));
  }
});

test("entering an in-memory draft validates its model after another draft swept its saved default", async () => {
  window.history.pushState({}, "", "/new?dir=/tmp/lifecycle-a");
  localStorage.setItem("evener-hub.spawn-defaults./tmp/lifecycle-a", JSON.stringify({ model: "openai/gpt-5" }));
  localStorage.setItem("evener-hub.spawn-defaults./tmp/lifecycle-b", JSON.stringify({ model: "openai/retired-b" }));
  const catalog = deferred<ModelListResponse>();
  renderSpawn(readyClient((f) => f.on("model/list", () => catalog.promise)));
  await settled();
  await visitSpawnURL("/new?dir=/tmp/lifecycle-b");
  expect(modelValue().textContent).toBe("openai/retired-b");
  await visitSpawnURL("/new?dir=/tmp/lifecycle-a");
  await act(async () => catalog.resolve({ data: [{ provider: "openai", model: "gpt-5" }] }));
  expect(localStorage.getItem("evener-hub.spawn-defaults./tmp/lifecycle-b")).toBeNull();
  expect(modelValue().textContent).toBe("openai/gpt-5");
  await visitSpawnURL("/new?dir=/tmp/lifecycle-b");
  expect(modelValue().textContent).not.toContain("retired-b");
  expect(screen.getByText(/discarded last-used model openai\/retired-b/i)).toBeTruthy();
  await visitSpawnURL("/new?dir=/tmp/lifecycle-a");
  expect(modelValue().textContent).toBe("openai/gpt-5");
  expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
});

test("entering a new draft validates defaults saved after the global sweep", async () => {
  window.history.pushState({}, "", "/new?dir=/tmp/lifecycle-a");
  const catalog = deferred<ModelListResponse>();
  renderSpawn(readyClient((f) => f.on("model/list", () => catalog.promise)));
  await settled();
  await act(async () => catalog.resolve({ data: [{ provider: "openai", model: "gpt-5" }] }));
  localStorage.setItem("evener-hub.spawn-defaults./tmp/lifecycle-b", JSON.stringify({ model: "openai/retired-b" }));
  await visitSpawnURL("/new?dir=/tmp/lifecycle-b");
  expect(modelValue().textContent).not.toContain("retired-b");
  expect(screen.getByText(/discarded last-used model openai\/retired-b/i)).toBeTruthy();
});

test.each(["unknown", "empty", "error"])("global cleanup fails open for an %s catalog", async (kind) => {
  window.history.pushState({}, "", "/new?dir=/tmp/lifecycle-a");
  const saved = JSON.stringify({ model: "openai/retained" });
  localStorage.setItem("evener-hub.spawn-defaults./tmp/lifecycle-a", saved);
  localStorage.setItem("evener-hub.spawn-defaults.global.model", "openai/retained");
  const catalog = deferred<ModelListResponse>();
  renderSpawn(readyClient((f) => f.on("model/list", () => catalog.promise)));
  await settled();
  await act(async () => {
    if (kind === "error") catalog.reject(new Error("catalog unavailable"));
    else catalog.resolve({ data: kind === "unknown" ? [{ provider: "private", model: "other" }] : [] });
  });
  expect(modelValue().textContent).toBe("openai/retained");
  expect(localStorage.getItem("evener-hub.spawn-defaults./tmp/lifecycle-a")).toBe(saved);
  expect(localStorage.getItem("evener-hub.spawn-defaults.global.model")).toBe("openai/retained");
  expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
});

test("a draft's discard notice survives another draft selecting a model and clears on its own selection", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/lifecycle-a");
  localStorage.setItem("evener-hub.spawn-defaults./tmp/lifecycle-a", JSON.stringify({ model: "openai/retired-a" }));
  renderSpawn(readyClient());
  expect(await screen.findByText(/discarded last-used model openai\/retired-a/i)).toBeTruthy();
  await visitSpawnURL("/new?dir=/tmp/lifecycle-b");
  await user.click(modelTrigger());
  await user.click(await screen.findByRole("option", { name: /gpt-5/ }));
  expect(modelValue().textContent).toBe("openai/gpt-5");
  expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
  await visitSpawnURL("/new?dir=/tmp/lifecycle-a");
  expect(screen.getByText(/discarded last-used model openai\/retired-a/i)).toBeTruthy();
  await user.click(modelTrigger());
  await user.click(await screen.findByRole("option", { name: /gpt-5/ }));
  expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
});

test("two draft discard notices coexist across provider refresh and pane remount", async () => {
  window.history.pushState({}, "", "/new?dir=/tmp/lifecycle-a");
  localStorage.setItem("evener-hub.spawn-defaults./tmp/lifecycle-a", JSON.stringify({ model: "openai/retired-a" }));
  localStorage.setItem("evener-hub.spawn-defaults./tmp/lifecycle-b", JSON.stringify({ model: "openai/retired-b" }));
  let refreshed = false;
  const fake = readyClient((f) =>
    f.on("model/list", () => ({
      data: [
        { provider: "openai", model: "gpt-5" },
        ...(refreshed ? [] : [{ provider: "openai", model: "retired-b" }]),
      ],
    })),
  );
  connectionStore.getState().connect(fake);
  const mounted = renderSpawn(fake);
  expect(await screen.findByText(/discarded last-used model openai\/retired-a/i)).toBeTruthy();
  await visitSpawnURL("/new?dir=/tmp/lifecycle-b");
  expect(modelValue().textContent).toBe("openai/retired-b");
  refreshed = true;
  await act(async () => credentialsStore.getState().fetch());
  expect(await screen.findByText(/discarded last-used model openai\/retired-b/i)).toBeTruthy();
  await visitSpawnURL("/new?dir=/tmp/lifecycle-a");
  expect(screen.getByText(/discarded last-used model openai\/retired-a/i)).toBeTruthy();
  mounted.unmount();
  renderSpawn(fake);
  await settled();
  expect(screen.getByText(/discarded last-used model openai\/retired-a/i)).toBeTruthy();
  await visitSpawnURL("/new?dir=/tmp/lifecycle-b");
  expect(screen.getByText(/discarded last-used model openai\/retired-b/i)).toBeTruthy();
});

test.each(["evener", "external"])("%s scoped catalogs cannot sweep unrelated Evener defaults", async (harness) => {
  window.history.pushState({}, "", "/new?dir=/tmp/lifecycle-a");
  localStorage.setItem("evener-hub.spawn-defaults./tmp/lifecycle-a", JSON.stringify({ harness }));
  const valid = JSON.stringify({ model: "openai/gpt-5", access_mode: "plan" });
  const unknown = JSON.stringify({ model: "private/secret", reasoning_effort: "high" });
  localStorage.setItem("evener-hub.spawn-defaults./tmp/unrelated", valid);
  localStorage.setItem("evener-hub.spawn-defaults./tmp/unknown", unknown);
  localStorage.setItem(
    "evener-hub.spawn-defaults./tmp/stale",
    JSON.stringify({ model: "openai/retired", access_mode: "plan" }),
  );
  localStorage.setItem("evener-hub.spawn-defaults./tmp/malformed", JSON.stringify({ model: "unqualified" }));
  localStorage.setItem("evener-hub.spawn-defaults.global.model", "openai/gpt-5");
  const fake = readyClient((f) =>
    f.on("model/list", (params) => ({
      data:
        params.harness === "evener" && params.cwd === undefined
          ? [{ provider: "openai", model: "gpt-5" }]
          : [{ provider: "openai", model: "scoped-only" }],
    })),
  );
  renderSpawn(fake);
  await settled();
  expect(localStorage.getItem("evener-hub.spawn-defaults./tmp/unrelated")).toBe(valid);
  expect(localStorage.getItem("evener-hub.spawn-defaults.global.model")).toBe("openai/gpt-5");
  expect(localStorage.getItem("evener-hub.spawn-defaults./tmp/unknown")).toBe(unknown);
  expect(JSON.parse(localStorage.getItem("evener-hub.spawn-defaults./tmp/stale") ?? "null")).toEqual({
    access_mode: "plan",
  });
  expect(localStorage.getItem("evener-hub.spawn-defaults./tmp/malformed")).toBeNull();
  expect(modelListRequests(fake).some((params) => params.harness === "evener" && params.cwd === undefined)).toBe(true);
});

test.each(["native-model", "openai/native-model"])(
  "Evener cleanup preserves an external draft's live %s model",
  async (model) => {
    window.history.pushState({}, "", "/new?dir=/tmp/lifecycle-a");
    localStorage.setItem("evener-hub.spawn-defaults./tmp/lifecycle-a", JSON.stringify({ harness: "external", model }));
    renderSpawn(readyClient((f) => f.on("model/list", () => ({ data: [{ provider: "openai", model: "gpt-5" }] }))));
    await settled();
    expect(modelValue().textContent).toBe(model);
    expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
  },
);

test.each([false, true])("project navigation isolates stale-model notices (late catalog: %s)", async (late) => {
  window.history.pushState({}, "", "/new?dir=/tmp/review-a");
  localStorage.setItem("evener-hub.spawn-defaults./tmp/review-a", JSON.stringify({ model: "openai/retired" }));
  const catalog = deferred<ModelListResponse>();
  const fake = readyClient((f) =>
    f.on("model/list", ({ harness, cwd }) =>
      harness === "evener" && cwd === undefined ? catalog.promise : { data: [{ provider: "openai", model: "gpt-5" }] },
    ),
  );
  renderSpawn(fake, true, { connectStore: false });
  await waitFor(() => expect(fake.calls.some((c) => c.method === "model/list")).toBe(true));
  if (late) await visitSpawnURL("/new?dir=/tmp/review-b");
  await act(async () => catalog.resolve({ data: [{ provider: "openai", model: "gpt-5" }] }));
  if (!late) {
    expect(await screen.findByText(/discarded last-used model openai\/retired/i)).toBeTruthy();
    await visitSpawnURL("/new?dir=/tmp/review-b");
  }
  expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
  expect(modelValue().textContent).not.toContain("retired");
});

test.each([false, true])("stale-model sweep retires its originating draft (navigate: %s)", async (navigate) => {
  window.history.pushState({}, "", "/new?dir=/tmp/review-a");
  localStorage.setItem("evener-hub.spawn-defaults./tmp/review-a", JSON.stringify({ model: "openai/retired" }));
  localStorage.setItem("evener-hub.spawn-defaults./tmp/review-b", JSON.stringify({ model: "openai/gpt-5" }));
  const catalog = deferred<ModelListResponse>();
  const fake = readyClient((f) =>
    f.on("model/list", ({ harness, cwd }) =>
      harness === "evener" && cwd === undefined ? catalog.promise : { data: [{ provider: "openai", model: "gpt-5" }] },
    ),
  );
  renderSpawn(fake, true, { connectStore: false });
  await waitFor(() => expect(fake.calls.some((c) => c.method === "model/list")).toBe(true));
  expect(modelValue().textContent).toBe("openai/retired");
  if (navigate) await visitSpawnURL("/new?dir=/tmp/review-b");
  await act(async () => catalog.resolve({ data: [{ provider: "openai", model: "gpt-5" }] }));
  if (navigate) {
    expect(modelValue().textContent).toBe("openai/gpt-5");
    expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
    await visitSpawnURL("/new?dir=/tmp/review-a");
  }
  expect(modelValue().textContent).not.toContain("retired");
  expect(screen.getByText(/discarded last-used model openai\/retired/i)).toBeTruthy();
});

test("stale-model sweep preserves a newer user selection in its originating draft and isolates B", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/review-a");
  localStorage.setItem("evener-hub.spawn-defaults./tmp/review-a", JSON.stringify({ model: "openai/retired" }));
  localStorage.setItem("evener-hub.spawn-defaults./tmp/review-b", JSON.stringify({ model: "openai/gpt-5" }));
  const catalog = deferred<ModelListResponse>();
  let refreshing = false;
  let refreshRequested = false;
  const fake = readyClient((f) =>
    f.on("model/list", ({ harness, cwd }) => {
      if (refreshing && harness === "evener" && cwd === undefined) {
        refreshRequested = true;
        return catalog.promise;
      }
      return {
        data: [
          { provider: "openai", model: "retired" },
          { provider: "openai", model: "gpt-5" },
        ],
      };
    }),
  );
  connectionStore.getState().connect(fake);
  renderSpawn(fake);
  await settled();
  refreshing = true;
  await act(async () => credentialsStore.getState().fetch());
  await waitFor(() => expect(refreshRequested).toBe(true));
  await user.click(modelTrigger());
  await user.clear(await screen.findByRole("combobox", { name: "Model" }));
  await user.click(await screen.findByRole("option", { name: /gpt-5/ }));
  expect(modelValue().textContent).toBe("openai/gpt-5");
  await visitSpawnURL("/new?dir=/tmp/review-b");
  expect(modelValue().textContent).toBe("openai/gpt-5");
  await act(async () => catalog.resolve({ data: [{ provider: "openai", model: "gpt-5" }] }));
  expect(modelValue().textContent).toBe("openai/gpt-5");
  expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
  await visitSpawnURL("/new?dir=/tmp/review-a");
  expect(modelValue().textContent).toBe("openai/gpt-5");
  expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
});

test("stale-model sweep snapshots the current draft on provider refresh after navigation", async () => {
  window.history.pushState({}, "", "/new?dir=/tmp/review-a");
  localStorage.setItem("evener-hub.spawn-defaults./tmp/review-a", JSON.stringify({ model: "openai/gpt-5" }));
  localStorage.setItem("evener-hub.spawn-defaults./tmp/review-b", JSON.stringify({ model: "openai/retired" }));
  const catalog = deferred<ModelListResponse>();
  let refreshing = false;
  let refreshRequested = false;
  const fake = readyClient((f) =>
    f.on("model/list", ({ harness, cwd }) => {
      if (refreshing && harness === "evener" && cwd === undefined) {
        refreshRequested = true;
        return catalog.promise;
      }
      return {
        data: [
          { provider: "openai", model: "retired" },
          { provider: "openai", model: "gpt-5" },
        ],
      };
    }),
  );
  connectionStore.getState().connect(fake);
  renderSpawn(fake);
  await settled();
  await waitFor(() => expect(fake.calls.some((c) => c.method === "model/list")).toBe(true));
  await visitSpawnURL("/new?dir=/tmp/review-b");
  expect(modelValue().textContent).toBe("openai/retired");
  refreshing = true;
  await act(async () => credentialsStore.getState().fetch());
  await waitFor(() => expect(refreshRequested).toBe(true));
  await visitSpawnURL("/new?dir=/tmp/review-a");
  await act(async () => catalog.resolve({ data: [{ provider: "openai", model: "gpt-5" }] }));
  expect(modelValue().textContent).toBe("openai/gpt-5");
  expect(screen.queryByText(/discarded last-used model/i)).toBeNull();
  await visitSpawnURL("/new?dir=/tmp/review-b");
  expect(modelValue().textContent).not.toContain("retired");
  expect(screen.getByText(/discarded last-used model openai\/retired/i)).toBeTruthy();
});

test("project navigation clears the old default-model gate while the new resolve is pending", async () => {
  window.history.pushState({}, "", "/new?dir=/tmp/review-a");
  const next = deferred<LaunchConfigResolved>();
  const fake = readyClient((f) =>
    f.on("evener/launch/resolve", ({ cwd }) =>
      cwd === "/tmp/review-a" ? { effective: {}, layers: {}, provenance: {} } : next.promise,
    ),
  );
  renderSpawn(fake);
  await waitFor(() => expect(modelState()).toBe("required"));
  await visitSpawnURL("/new?dir=/tmp/review-b");
  await waitFor(() =>
    expect(
      fake.calls.some(
        (c) => c.method === "evener/launch/resolve" && (c.params as { cwd?: string }).cwd === "/tmp/review-b",
      ),
    ).toBe(true),
  );
  expect(modelState()).not.toBe("required");
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false);
  await act(async () =>
    next.resolve({ effective: { model: "anthropic/claude-sonnet-4-5" }, layers: {}, provenance: {} }),
  );
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false);
});

test.each(["settled error", "late error"])(
  "project navigation isolates advanced path validation: %s",
  async (scenario) => {
    const user = setupUser();
    window.history.pushState({}, "", "/new?dir=/tmp/review-a");
    const validation = deferred<{ path: string; valid: boolean; error: string }>();
    const fake = readyClient((f) => {
      f.on("evener/launch/schema", () => ({
        options: [
          {
            field: "agent",
            wireField: "agent",
            label: "Agent",
            kind: "text",
            group: "general",
            pathKind: "command",
            perLaunch: true,
          },
        ],
      }));
      f.on("evener/path/validate", ({ path }) =>
        path === "review-agent" ? validation.promise : { path, valid: true },
      );
    });
    renderSpawn(fake);
    await user.click(screen.getByText("Advanced"));
    fireEvent.change(screen.getByLabelText("Agent"), { target: { value: "review-agent" } });
    const finish = async () =>
      act(async () => validation.resolve({ path: "review-agent", valid: false, error: "review-a-invalid" }));
    if (scenario === "settled error") {
      await finish();
      expect(screen.getByText("review-a-invalid")).toBeTruthy();
    }
    await visitSpawnURL("/new?dir=/tmp/review-b");
    if (scenario === "late error") await finish();
    expect((screen.getByLabelText("Agent") as HTMLInputElement).value).toBe("");
    expect(screen.queryByText("review-a-invalid")).toBeNull();
    // Navigation must not collapse the intentionally mounted advanced controls.
    expect(screen.getByRole("button", { name: "Show resolved config" })).toBeTruthy();
  },
);

test.each(["settled success", "settled error", "late success", "late error"])(
  "project navigation isolates advanced config preview: %s",
  async (scenario) => {
    const user = setupUser();
    window.history.pushState({}, "", "/new?dir=/tmp/review-a");
    const preview = deferred<LaunchConfigResolved>();
    let previewRequested = false;
    const fake = readyClient((f) =>
      f.on("evener/launch/resolve", ({ cwd }) =>
        previewRequested && cwd === "/tmp/review-a"
          ? preview.promise
          : { effective: { model: "anthropic/claude-sonnet-4-5" }, layers: {}, provenance: {} },
      ),
    );
    renderSpawn(fake);
    await waitFor(() => expect(fake.calls.some((c) => c.method === "evener/launch/resolve")).toBe(true));
    await user.click(screen.getByText("Advanced"));
    previewRequested = true;
    await user.click(screen.getByRole("button", { name: "Show resolved config" }));
    const finish = async () =>
      act(async () => {
        if (scenario.endsWith("error")) preview.reject(new Error("review-a-resolve-error"));
        else preview.resolve({ effective: { model: "review-a-resolved-model" }, layers: {}, provenance: {} });
      });
    if (scenario.startsWith("settled")) {
      await finish();
      if (scenario.endsWith("error")) expect(screen.getByText(/review-a-resolve-error/)).toBeTruthy();
      else
        expect(screen.getByRole("group", { name: "Resolved config" }).textContent).toContain("review-a-resolved-model");
    }
    await visitSpawnURL("/new?dir=/tmp/review-b");
    if (scenario.startsWith("late")) await finish();
    expect(screen.queryByRole("group", { name: "Resolved config" })).toBeNull();
    expect(screen.queryByText(/review-a-resolve-error/)).toBeNull();
    await user.click(screen.getByRole("button", { name: "Show resolved config" }));
    expect((await screen.findByRole("group", { name: "Resolved config" })).textContent).toContain(
      "anthropic/claude-sonnet-4-5",
    );
  },
);

test.each(["%20/tmp/review-a%20", "%20%20"])(
  "URL directory normalization preserves draft and launch identity: %s",
  async (dir) => {
    const user = setupUser();
    window.history.pushState({}, "", "/new?dir=/tmp/review-a");
    const fake = readyClient();
    renderSpawn(fake);
    await fillPrompt(user, "normalized-draft");
    await visitSpawnURL(`/new?dir=${dir}`);
    expect(promptField().textContent).toBe("normalized-draft");
    await user.click(screen.getByTestId("spawn-submit"));
    await waitFor(() => expect(fake.calls.some((c) => c.method === "thread/start")).toBe(true));
    expect(fake.calls.find((c) => c.method === "thread/start")?.params).toMatchObject({
      cwd: "/tmp/review-a",
      input: [{ type: "text", text: "normalized-draft" }],
    });
  },
);

test("directory picker assigns the unscoped draft and restores each project's launch settings", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new");
  const fake = readyClient();
  const mounted = renderSpawn(fake);
  await fillPrompt(user, "unscoped-sentinel");
  fireEvent.change(effortControl(), { target: { value: "high" } });
  mounted.unmount();
  renderSpawn(fake);
  expect(promptField().textContent).toBe("unscoped-sentinel");
  await setWorkingDir(user, "/tmp/draft-a");
  await pickModel(user, "gpt-5", "openai/gpt-5");
  await user.click(screen.getByText("Advanced"));
  await user.click(accessRowTrigger());
  await user.selectOptions(screen.getByLabelText("Access mode"), "Read-only");
  await user.selectOptions(screen.getByLabelText("Harness"), "evener");
  await setWorkingDir(user, "/tmp/draft-b");
  expect(promptField().textContent).toBe("");
  expect((effortControl() as HTMLSelectElement).value).toBe("");
  await fillPrompt(user, "draft-b-sentinel");
  await setWorkingDir(user, "/tmp/draft-a");
  expect(promptField().textContent).toBe("unscoped-sentinel");
  expect((effortControl() as HTMLSelectElement).value).toBe("high");
  expect(modelValue().textContent).toBe("openai/gpt-5");
  expect((screen.getByLabelText("Access mode") as HTMLSelectElement).value).toBe("read-only");
  expect((screen.getByLabelText("Harness") as HTMLSelectElement).value).toBe("evener");
  await setWorkingDir(user, "/tmp/draft-b");
  expect(promptField().textContent).toBe("draft-b-sentinel");
});

test("URL prefill is applied to its project but not replayed over edits on remount", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a&prompt=seed");
  const fake = readyClient();
  const mounted = renderSpawn(fake);
  // Sync ProseMirror's selection to the end before typing so its 20ms
  // mount-focus selection sync cannot outrace user.type()'s async click
  // selectionchange in jsdom and snap the caret back to offset 0.
  selectEditorText(promptField(), promptField().textContent?.length ?? 0);
  await user.type(promptField(), "-edited", { skipClick: true });
  mounted.unmount();
  renderSpawn(fake);
  expect(promptField().textContent).toBe("seed-edited");
  await visitSpawnURL("/new?dir=/tmp/draft-b&prompt=other-seed");
  expect(promptField().textContent).toBe("other-seed");
  await visitSpawnURL("/new?dir=/tmp/draft-a");
  expect(promptField().textContent).toBe("seed-edited");
  await visitSpawnURL("/new?prompt=replacement");
  expect(promptField().textContent).toBe("replacement");
});

test("unchanged URL directory prefill does not replace a picker-selected draft on remount", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/review-a");
  const fake = readyClient();
  const mounted = renderSpawn(fake);
  await setWorkingDir(user, "/tmp/review-b");
  await fillPrompt(user, "picker-draft");
  mounted.unmount();
  renderSpawn(fake);
  expectWorkingDir("/tmp/review-b");
  expect(promptField().textContent).toBe("picker-draft");
  await visitSpawnURL("/new?dir=/tmp/review-a");
  expectWorkingDir("/tmp/review-a");
  expect(promptField().textContent).toBe("");
});

test.each(["unrelated field", "newer same field", "other project"])(
  "late advanced path validation preserves %s edits after remount",
  async (scenario) => {
    const user = setupUser();
    window.history.pushState({}, "", "/new?dir=/tmp/review-a");
    const validation = deferred<{ path: string; valid: boolean }>();
    const fake = readyClient((f) => {
      f.on("evener/launch/schema", () => ({
        options: [
          {
            field: "agent",
            wireField: "agent",
            label: "Agent",
            kind: "text",
            group: "general",
            pathKind: "command",
            perLaunch: true,
          },
          {
            field: "maxRounds",
            wireField: "maxRounds",
            label: "Max rounds",
            kind: "integer",
            group: "general",
            perLaunch: true,
          },
        ],
      }));
      f.on("evener/path/validate", ({ path }) =>
        path === "review-agent" ? validation.promise : { path, valid: true },
      );
    });
    const mounted = renderSpawn(fake);
    await user.click(screen.getByText("Advanced"));
    fireEvent.change(screen.getByLabelText("Agent"), { target: { value: "review-agent" } });
    mounted.unmount();
    renderSpawn(fake);
    await user.click(screen.getByText("Advanced"));
    fireEvent.change(screen.getByLabelText("Max rounds"), { target: { value: "7" } });
    if (scenario === "newer same field") {
      fireEvent.change(screen.getByLabelText("Agent"), { target: { value: "review-new" } });
    }
    if (scenario === "other project") {
      await visitSpawnURL("/new?dir=/tmp/review-b");
      fireEvent.change(screen.getByLabelText("Max rounds"), { target: { value: "9" } });
    }
    await act(async () => validation.resolve({ path: "review-agent", valid: scenario !== "newer same field" }));
    if (scenario === "other project") {
      expect((screen.getByLabelText("Max rounds") as HTMLInputElement).value).toBe("9");
      expect((screen.getByLabelText("Agent") as HTMLInputElement).value).toBe("");
      await visitSpawnURL("/new?dir=/tmp/review-a");
    }
    expect((screen.getByLabelText("Max rounds") as HTMLInputElement).value).toBe("7");
    const agent = scenario === "newer same field" ? "review-new" : "review-agent";
    expect((screen.getByLabelText("Agent") as HTMLInputElement).value).toBe(agent);
    await user.click(screen.getByTestId("spawn-submit"));
    await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
      cwd: "/tmp/review-a",
      launchOverrides: { agent, maxRounds: 7 },
    });
  },
);

test("successful creation preserves edits made while directory preflight was pending", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
  const validation = deferred<{ path: string; valid: boolean }>();
  const fake = readyClient((f) => f.on("evener/path/validate", () => validation.promise));
  renderSpawn(fake);
  await fillPrompt(user, "submitted-sentinel");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/path/validate")).toBe(true));
  selectEditorText(promptField(), promptField().textContent?.length ?? 0);
  await user.type(promptField(), "-newer", { skipClick: true });
  await act(async () => validation.resolve({ path: "/tmp/draft-a", valid: true }));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    input: [{ type: "text", text: "submitted-sentinel" }],
  });
  expect(promptField().textContent).toBe("submitted-sentinel-newer");
});

test("directory preflight submits its captured share while preserving newer prompt edits", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
  const validation = deferred<{ path: string; valid: boolean }>();
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => {
    f.on("evener/path/validate", () => validation.promise);
    f.on("thread/start", () => started.promise);
  });
  renderSpawn(fake);
  await fillPrompt(user, "submitted-sentinel");
  const share = { type: "shareText", path: "/new", id: "preflight-share", text: "from-extension-content" };
  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/path/validate")).toBe(true));
  const prompt = promptField().textContent ?? "";
  const sharedSuffix = prompt.lastIndexOf("content");
  insertEditorTextAt(promptField(), sharedSuffix, "article", sharedSuffix + "content".length);
  await act(async () => validation.resolve({ path: "/tmp/draft-a", valid: true }));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    input: [{ type: "text", text: "submitted-sentinel\n\nfrom-extension-content" }],
  });
  expect(promptField().textContent).toBe("submitted-sentinel\n\nfrom-extension-article");
  expect(
    postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
  ).toEqual([]);
  await act(async () => started.resolve(startResponse("local:abc123")));
  expect(promptField().textContent).toBe("submitted-sentinel\n\nfrom-extension-article");
  expect(
    postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
  ).toEqual([{ type: "sharePlaced", path: "/new", id: share.id }]);
});

test("late missing-directory preflight keeps Create and start with its originating draft", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
  const validation = deferred<{ path: string; valid: boolean }>();
  const fake = readyClient((f) => f.on("evener/path/validate", () => validation.promise));
  renderSpawn(fake);
  await fillPrompt(user, "draft-a-sentinel");
  await user.click(screen.getByTestId("spawn-submit"));
  await visitSpawnURL("/new?dir=/tmp/draft-b");
  await fillPrompt(user, "draft-b-sentinel");
  await act(async () => validation.resolve({ path: "/tmp/draft-a", valid: false }));
  expect(screen.queryByRole("dialog")).toBeNull();
  await visitSpawnURL("/new?dir=/tmp/draft-a");
  await user.click(await screen.findByRole("button", { name: "Create & start" }));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  expect(fake.calls.find((call) => call.method === "evener/dirs/create")?.params).toEqual({ path: "/tmp/draft-a" });
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    cwd: "/tmp/draft-a",
    input: [{ type: "text", text: "draft-a-sentinel" }],
  });
  await visitSpawnURL("/new?dir=/tmp/draft-b");
  expect(promptField().textContent).toBe("draft-b-sentinel");
});

test("late successful creation clears only the originating draft across remount and project navigation", async () => {
  installCanvasStubs();
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
  const started = deferred<ThreadStartResponse>();
  const secondStarted = deferred<ThreadStartResponse>();
  let startCount = 0;
  const fake = readyClient((f) =>
    f.on("thread/start", () => {
      startCount += 1;
      return startCount === 1 ? started.promise : secondStarted.promise;
    }),
  );
  const mounted = renderSpawn(fake);
  await fillPrompt(user, "submitted-sentinel");
  const share = { type: "shareText", path: "/new", id: "share-id", text: "from-extension" };
  const deliver = (path: string) =>
    act(() => {
      window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify({ ...share, path }) }));
    });
  deliver("/s/elsewhere");
  expect(promptField().textContent).toBe("submitted-sentinel");
  deliver("/new");
  deliver("/new");
  expect(completionDraft("/tmp/draft-a").fields.getState().prompt).toBe("submitted-sentinel\n\nfrom-extension");
  expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(0);
  act(() => pastePngInto(promptField(), "submitted.png"));
  await screen.findByRole("button", { name: "View submitted.png" });
  fireEvent.change(effortControl(), { target: { value: "high" } });
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  mounted.unmount();
  renderSpawn(fake);
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(true);
  await visitSpawnURL("/new?dir=/tmp/draft-b");
  await fillPrompt(user, "other-project-sentinel");
  deliver("/new");
  expect(completionDraft("/tmp/draft-b").fields.getState().prompt).toBe("other-project-sentinel");
  act(() => pastePngInto(promptField(), "other.png"));
  await screen.findByRole("button", { name: "View other.png" });
  await act(async () => started.resolve(startResponse("local:abc123")));
  expect(postMessage.mock.calls.map(([value]) => JSON.parse(value))).toContainEqual({
    type: "sharePlaced",
    path: "/new",
    id: share.id,
  });
  expect(promptField().textContent).toBe("other-project-sentinel[image 1]");
  expect(screen.getByRole("button", { name: "View other.png" })).toBeTruthy();
  await visitSpawnURL("/new?dir=/tmp/draft-a");
  expect(promptField().textContent).toBe("");
  expect(screen.queryByTestId("attachment-tile")).toBeNull();
  expect((effortControl() as HTMLSelectElement).value).toBe("high");
  expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false);
  expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1);
  expect(localStorage.getItem("evener-hub.spawn-defaults.global.working_dir")).toBe("/tmp/draft-a");
  await visitSpawnURL("/new?dir=/tmp/draft-b");
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(2));
  await act(async () => secondStarted.resolve(startResponse("local:def456")));
  expect(completionDraft("/tmp/draft-b").fields.getState().prompt).toBe("");
  expect(
    postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
  ).toEqual([{ type: "sharePlaced", path: "/new", id: share.id }]);
});

test.each(["desktop", "mobile"])(
  "%s directory pick carries the pending share without merging the projects' drafts",
  async (surface) => {
    const agent = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
    const postMessage = vi.fn();
    vi.stubGlobal("ReactNativeWebView", { postMessage });
    onTestFinished(() => {
      agent.mockRestore();
      vi.unstubAllGlobals();
    });
    const user = setupUser();
    window.history.pushState({}, "", "/new?dir=/tmp/share-owner-a");
    const started = deferred<ThreadStartResponse>();
    const fake = readyClient((f) => f.on("thread/start", () => started.promise));
    renderSpawn(fake);
    await fillPrompt(user, "project-a-draft\n\nextension-content");
    const projectA = completionDraft("/tmp/share-owner-a");
    act(() => projectA.fields.setState({ manager: true }));
    await visitSpawnURL("/new?dir=/tmp/share-owner-b");
    await fillPrompt(user, "project-b-draft");
    const projectB = completionDraft("/tmp/share-owner-b");
    act(() => projectB.fields.setState({ manager: false, harness: "external" }));
    await visitSpawnURL("/new?dir=/tmp/share-owner-a");

    const share = { type: "shareText", path: "/new", id: "moving-share", text: "extension-content" };
    act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
    expect(promptField().textContent).toBe("project-a-draft\n\nextension-content\n\nextension-content");
    const prompt = promptField();
    selectEditorText(prompt, prompt.textContent?.length ?? 0);
    await user.paste("\n\nlocal-edit");
    expect(promptField().textContent).toBe("project-a-draft\n\nextension-content\n\nextension-content\n\nlocal-edit");
    if (surface === "desktop") await setWorkingDir(user, "/tmp/share-owner-b");
    else {
      await user.click(screen.getByLabelText(/^Working directory:/, { selector: "button:not(#spawn-cwd)" }));
      const input = await screen.findByRole("textbox", { name: "Path" });
      await settled();
      await user.clear(input);
      await user.type(input, "/tmp/share-owner-b");
      await user.type(input, "{Enter}");
      const confirm = screen.getByRole("button", { name: "Use this folder" });
      await waitFor(() => expect((confirm as HTMLButtonElement).disabled).toBe(false));
      await user.click(confirm);
      await waitFor(() => expectWorkingDir("/tmp/share-owner-b"));
    }
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(localStorage.getItem(LAST_WORKING_DIR_KEY)).toBe("/tmp/share-owner-b");
    await settled();

    expect(projectA.fields.getState()).toMatchObject({
      prompt: "project-a-draft\n\nextension-content\n\nlocal-edit",
      pendingShares: [],
      manager: true,
    });
    expect(projectB.fields.getState()).toMatchObject({
      prompt: "project-b-draft\n\nextension-content",
      pendingShares: [{ id: share.id }],
      manager: false,
      harness: "external",
    });
    expect([...pendingShareIds(projectA), ...pendingShareIds(projectB)]).toEqual([share.id]);
    expect(
      postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
    ).toEqual([]);

    expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false);
    await user.click(screen.getByTestId("spawn-submit"));
    await settled();
    expect(fake.calls.map((call) => call.method)).toContain("thread/start");
    expect(
      postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
    ).toEqual([]);
    await act(async () => started.resolve(startResponse("local:share-owner-b")));
    expect(
      postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
    ).toEqual([{ type: "sharePlaced", path: "/new", id: share.id }]);
  },
);

test("an explicit prompt prefill detaches a pending share and stale redelivery cannot replace it", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/prefilled-share");
  const fake = readyClient();
  renderSpawn(fake);
  await settled();
  await fillPrompt(user, "old-draft");
  const share = { type: "shareText", path: "/new", id: "prefilled-share", text: "extension-content" };
  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  expect(pendingShareIds(completionDraft("/tmp/prefilled-share"))).toEqual([share.id]);

  await visitSpawnURL("/new?dir=/tmp/prefilled-share&prompt=command-palette-prompt");
  expect(promptField().textContent).toBe("command-palette-prompt");
  expect(pendingShareIds(completionDraft("/tmp/prefilled-share"))).toEqual([]);
  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  expect(promptField().textContent).toBe("command-palette-prompt");

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    input: [{ type: "text", text: "command-palette-prompt" }],
  });
  expect(
    postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
  ).toEqual([]);

  await visitSpawnURL("/new?dir=/tmp/reoffer-target");
  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  expect(promptField().textContent).toBe("extension-content");
  expect(pendingShareIds(completionDraft("/tmp/reoffer-target"))).toEqual([share.id]);
});

test("edited share edges travel with their project while unrelated identical text stays behind", async () => {
  installCanvasStubs();
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/edited-share-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await fillPrompt(user, "project-a-draft\n\nextension-content");
  const projectA = completionDraft("/tmp/edited-share-a");
  await visitSpawnURL("/new?dir=/tmp/edited-share-b");
  await fillPrompt(user, "project-b-draft");
  const projectB = completionDraft("/tmp/edited-share-b");
  await visitSpawnURL("/new?dir=/tmp/edited-share-a");

  const share = { type: "shareText", path: "/new", id: "edited-share", text: "extension-content" };
  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  const sourceText = "project-a-draft\n\nextension-content\n\nextension-content";
  expect(promptField().textContent).toBe(sourceText);
  const shareStart = sourceText.lastIndexOf(share.text);
  insertEditorTextAt(promptField(), shareStart, "E", shareStart + 1);
  const firstEdit = "project-a-draft\n\nextension-content\n\nExtension-content";
  expect(promptField().textContent).toBe(firstEdit);
  const lastChar = firstEdit.lastIndexOf("Extension-content") + "Extension-content".length - 1;
  insertEditorTextAt(promptField(), lastChar, "!", lastChar + 1);
  expect(promptField().textContent).toBe("project-a-draft\n\nextension-content\n\nExtension-conten!");

  await setWorkingDir(user, "/tmp/edited-share-b");
  expect(projectA.fields.getState()).toMatchObject({
    prompt: "project-a-draft\n\nextension-content",
    pendingShares: [],
  });
  expect(projectB.fields.getState()).toMatchObject({
    prompt: "project-b-draft\n\nExtension-conten!",
    pendingShares: [{ id: share.id, text: "Extension-conten!" }],
  });

  await user.click(screen.getByTestId("spawn-submit"));
  await settled();
  const submittedPrompt = projectB.fields.getState().prompt;
  act(() => {
    projectB.fields.setState({
      prompt: `${submittedPrompt}\n\nnewer-share-content`,
      promptRevision: projectB.fields.getState().promptRevision + 1,
      pendingShares: [
        {
          id: "newer-share",
          text: "newer-share-content",
          start: submittedPrompt.length + 2,
          stagedIds: [],
          filesBrought: 0,
        },
      ],
    });
  });
  expect(postMessage.mock.calls.filter(([value]) => JSON.parse(value).type === "sharePlaced")).toEqual([]);
  await act(async () => started.resolve(startResponse("local:edited-share")));
  expect(
    postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
  ).toEqual([{ type: "sharePlaced", path: "/new", id: share.id }]);
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    input: [{ type: "text", text: "project-b-draft\n\nExtension-conten!" }],
  });
  expect(projectB.fields.getState()).toMatchObject({
    pendingShares: [{ id: "newer-share", text: "newer-share-content" }],
  });
});

test("replacing the entire shared span in one edit detaches it from an unrelated start", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/deleted-share-a");
  const fake = readyClient();
  renderSpawn(fake);
  await fillPrompt(user, "project-a-draft");
  const projectA = completionDraft("/tmp/deleted-share-a");
  const share = { type: "shareText", path: "/new", id: "deleted-share", text: "extension-content" };
  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  const sourceText = "project-a-draft\n\nextension-content";
  const shareStart = sourceText.indexOf(share.text);
  const unrelatedReplacement = "extension-unrelated-content";
  insertEditorTextAt(promptField(), shareStart, unrelatedReplacement, shareStart + share.text.length);
  expect(promptField().textContent).toBe(`project-a-draft\n\n${unrelatedReplacement}`);
  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  expect(promptField().textContent).toBe(`project-a-draft\n\n${unrelatedReplacement}`);
  expect(pendingShareIds(projectA)).toEqual([]);
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    input: [{ type: "text", text: `project-a-draft\n\n${unrelatedReplacement}` }],
  });
  expect(
    postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
  ).toEqual([]);
});

test("assigning an unscoped launch its first directory keeps the share with that draft", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new");
  renderSpawn(readyClient());
  await settled();
  await fillPrompt(user, "unscoped-draft");
  const unscoped = completionDraft("");
  const share = { type: "shareText", path: "/new", id: "first-directory-share", text: "extension-content" };
  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));

  await setWorkingDir(user, "/tmp/first-directory");
  const selected = completionDraft("/tmp/first-directory");
  expect(selected.fields).toBe(unscoped.fields);
  expect(selected.fields.getState()).toMatchObject({
    prompt: "unscoped-draft\n\nextension-content",
    pendingShares: [{ id: share.id, text: share.text }],
  });
  expect(
    postMessage.mock.calls.map(([value]) => JSON.parse(value)).filter((message) => message.type === "sharePlaced"),
  ).toEqual([]);
});

test("plain-text editing keeps omitted command names empty in the launch draft", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/plain-text-editor");
  renderSpawn(readyClient());
  await fillPrompt(user, "plain text input");
  expect(completionDraft("/tmp/plain-text-editor").fields.getState()).toMatchObject({
    prompt: "plain text input",
    commandNames: [],
  });
});

test("restoring a project's effort never clamps it against the previous project's catalog", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/draft-a");
  const fake = readyClient((f) => {
    f.on("model/list", ({ cwd }) => ({
      data: [
        {
          provider: "anthropic",
          model: "claude-sonnet-4-5",
          displayName: "anthropic/claude-sonnet-4-5",
          reasoningEffortLevels: cwd === "/tmp/draft-b" ? ["low"] : ["high"],
        },
      ],
    }));
    f.on("evener/launch/resolve", () => ({
      effective: { model: "anthropic/claude-sonnet-4-5" },
      layers: {},
      provenance: {},
    }));
  });
  renderSpawn(fake);
  await waitFor(() => expect(effortOptionValues()).toEqual(["", "high", "none"]));
  await user.selectOptions(effortControl(), "high");
  await visitSpawnURL("/new?dir=/tmp/draft-b");
  await waitFor(() => expect(effortOptionValues()).toEqual(["", "low", "none"]));
  await visitSpawnURL("/new?dir=/tmp/draft-a");
  expect((effortControl() as HTMLSelectElement).value).toBe("high");
  await waitFor(() => expect(effortOptionValues()).toEqual(["", "high", "none"]));
  expect((effortControl() as HTMLSelectElement).value).toBe("high");
});
installSpawnTestHooks();

// RoboRev PR1131 finding 3: model/list can serialize an empty Go slice as
// `data: null` (appwire's ModelListResponse.Data carries no omitempty); the
// sweep and validation callbacks passed r.data straight into helpers that
// iterate it, so a null payload rejected the callback and skipped its work.
test("a null model/list payload does not reject the defaults sweep", async () => {
  window.history.pushState({}, "", "/new?dir=/tmp/null-catalog-sweep");
  localStorage.setItem(
    "evener-hub.spawn-defaults./tmp/null-catalog-sweep",
    JSON.stringify({ model: "openai/gpt-5", access_mode: "plan" }),
  );
  const fake = readyClient((f) => {
    f.on("model/list", () => ({ data: null }) as unknown as ModelListResponse);
  });
  renderSpawn(fake);
  await settled();
  // The sweep ran to completion instead of throwing: an unenumerated provider's
  // model is left alone (verdict "unknown"), so the blob is untouched.
  const raw = localStorage.getItem("evener-hub.spawn-defaults./tmp/null-catalog-sweep");
  expect(raw).not.toBeNull();
  expect(JSON.parse(raw as string)).toEqual({ model: "openai/gpt-5", access_mode: "plan" });
});

// RoboRev PR1131 finding 8: `branch` stayed component-local while SpawnForm
// persists across draft switches, so project B showed project A's branch until
// B's evener/git/head completed - and indefinitely whenever it failed.
test("the branch readout never shows the previous project's branch after a draft switch", async () => {
  const headA = deferred<{ head: string }>();
  const headB = deferred<{ head: string }>();
  const fake = readyClient((f) => {
    f.on("evener/git/head", ({ cwd }) => (cwd === "/tmp/branch-project-a" ? headA.promise : headB.promise));
  });
  window.history.pushState({}, "", "/new?dir=/tmp/branch-project-a");
  renderSpawn(fake);
  await settled();
  await act(async () => headA.resolve({ head: "feature-a" }));
  await waitFor(() => expect(screen.getByTestId("spawn-branch").textContent).toBe("feature-a"));

  await visitSpawnURL("/new?dir=/tmp/branch-project-b");
  // B's HEAD is still in flight: A's branch must not linger under B.
  expect(screen.queryByTestId("spawn-branch")).toBeNull();

  await act(async () => headB.resolve({ head: "feature-b" }));
  await waitFor(() => expect(screen.getByTestId("spawn-branch").textContent).toBe("feature-b"));
});

// RoboRev PR1131 finding 5: draft ownership was keyed on the readValues callback
// identity, which Spawn recreates via useCallback(..., [draft]) on every draft
// change. Returning to a draft after visiting another (A -> B -> A) yields a NEW
// callback identity for the SAME draft, so an in-flight path validation's error
// was dropped even though its field value still lives in A's own draft (the
// validation still wrote its `invalid` flag, silently hiding the message).
test("a draft re-entered after another keeps its late path-validation error", async () => {
  const user = setupUser();
  const validation = deferred<{ path: string; valid: boolean; error: string }>();
  const fake = readyClient((f) => {
    f.on("evener/launch/schema", () => ({
      options: [
        {
          field: "agent",
          wireField: "agent",
          label: "Agent",
          kind: "text",
          group: "general",
          pathKind: "command",
          perLaunch: true,
        },
      ],
    }));
    f.on("evener/path/validate", ({ path }) => (path === "review-agent" ? validation.promise : { path, valid: true }));
  });
  window.history.pushState({}, "", "/new?dir=/tmp/reentry-validation-a");
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  fireEvent.change(screen.getByLabelText("Agent"), { target: { value: "review-agent" } });

  // Visit another draft and come back: A's draft is the SAME object, but Spawn's
  // readValues useCallback produces a new identity for it.
  await visitSpawnURL("/new?dir=/tmp/reentry-validation-b");
  await visitSpawnURL("/new?dir=/tmp/reentry-validation-a");
  expect((screen.getByLabelText("Agent") as HTMLInputElement).value).toBe("review-agent");

  await act(async () => validation.resolve({ path: "review-agent", valid: false, error: "reentry-a-invalid" }));
  expect(await screen.findByText("reentry-a-invalid")).toBeTruthy();
});

// RoboRev PR1131 finding: the validation MESSAGE lived only in component-local
// `errors` while the `invalid` flag is draft-persisted in advancedValues. The
// sibling regression above only covers a validation that settles AFTER its
// draft is active again; a result that lands while the draft is INACTIVE still
// writes the flag (so collectAdvancedOverrides keeps dropping the field) but has
// no error to show when the draft is revisited. The field must not be silently
// excluded with no message.
test("a path-validation error that settles while its draft is inactive appears when the draft is revisited", async () => {
  const user = setupUser();
  const validation = deferred<{ path: string; valid: boolean; error: string }>();
  const fake = readyClient((f) => {
    f.on("evener/launch/schema", () => ({
      options: [
        {
          field: "agent",
          wireField: "agent",
          label: "Agent",
          kind: "text",
          group: "general",
          pathKind: "command",
          perLaunch: true,
        },
      ],
    }));
    f.on("evener/path/validate", ({ path }) => (path === "review-agent" ? validation.promise : { path, valid: true }));
  });
  window.history.pushState({}, "", "/new?dir=/tmp/inactive-validation-a");
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  fireEvent.change(screen.getByLabelText("Agent"), { target: { value: "review-agent" } });
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/path/validate")).toBe(true));

  // Leave A before the validator settles, so its rejection lands while B is active.
  await visitSpawnURL("/new?dir=/tmp/inactive-validation-b");
  await act(async () => validation.resolve({ path: "review-agent", valid: false, error: "inactive-a-invalid" }));

  // Returning to A finds the value and its draft-persisted invalid flag intact:
  // the field is still excluded from A's launch overrides...
  await visitSpawnURL("/new?dir=/tmp/inactive-validation-a");
  expect((screen.getByLabelText("Agent") as HTMLInputElement).value).toBe("review-agent");
  expect(completionDraft("/tmp/inactive-validation-a").fields.getState().advancedOverrides).toEqual({});
  // ...so the message explaining the exclusion must be available again.
  expect(await screen.findByText("inactive-a-invalid")).toBeTruthy();

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  const startParams = fake.calls.find((call) => call.method === "thread/start")?.params as
    | ThreadStartParams
    | undefined;
  expect(startParams?.cwd).toBe("/tmp/inactive-validation-a");
  // startThread omits an empty layer entirely, so accept either encoding: the
  // point is that the invalid field never reaches the server.
  expect(startParams?.launchOverrides ?? {}).toEqual({});
});

// The same loss through the other door the finding names: a pane remount
// recreates the component, so local `errors` starts empty even though the
// draft still holds the invalid field.
test("a remounted draft still shows the path-validation error stored with its invalid field", async () => {
  const user = setupUser();
  const fake = readyClient((f) => {
    f.on("evener/launch/schema", () => ({
      options: [
        {
          field: "agent",
          wireField: "agent",
          label: "Agent",
          kind: "text",
          group: "general",
          pathKind: "command",
          perLaunch: true,
        },
      ],
    }));
    f.on("evener/path/validate", ({ path }) =>
      path === "review-agent" ? { path, valid: false, error: "remount-a-invalid" } : { path, valid: true },
    );
  });
  window.history.pushState({}, "", "/new?dir=/tmp/remount-validation-a");
  const mounted = renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));
  fireEvent.change(screen.getByLabelText("Agent"), { target: { value: "review-agent" } });
  expect(await screen.findByText("remount-a-invalid")).toBeTruthy();

  mounted.unmount();
  renderSpawn(fake);
  await settled();
  await user.click(screen.getByText("Advanced"));

  expect((screen.getByLabelText("Agent") as HTMLInputElement).value).toBe("review-agent");
  expect(completionDraft("/tmp/remount-validation-a").fields.getState().advancedOverrides).toEqual({});
  expect(await screen.findByText("remount-a-invalid")).toBeTruthy();
});

function deliverSharedFile(
  path: string,
  id: string,
  text: string,
  file: { name: string; mediaType: string; data: string },
): void {
  deliverSharedFiles(path, id, text, [file]);
}

function deliverSharedFiles(
  path: string,
  id: string,
  text: string,
  files: readonly { name: string; mediaType: string; data: string }[],
): void {
  const deliver = (message: Record<string, unknown>) =>
    act(() => {
      window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(message) }));
    });
  deliver({ type: "shareBegin", path, id, text, fileCount: files.length });
  files.forEach((file, index) => {
    deliver({
      type: "shareFileChunk",
      path,
      id,
      index,
      chunkIndex: 0,
      chunkCount: 1,
      name: file.name,
      mediaType: file.mediaType,
      data: file.data,
    });
  });
  deliver({ type: "shareCommit", path, id });
}

function pendingShareIds(draft: ReturnType<typeof completionDraft>): string[] {
  return (draft.fields.getState().pendingShares ?? []).map((share) => share.id);
}

function sharePlacedMessages(postMessage: ReturnType<typeof vi.fn>): unknown[] {
  return postMessage.mock.calls
    .map(([raw]) => JSON.parse(raw as string))
    .filter((message) => message.type === "sharePlaced");
}

/** Makes the page look like the iPhone host shell: the native user agent and
 * the `ReactNativeWebView` bridge every `sharePlaced` is reported through. */
function stubIPhoneHost(): ReturnType<typeof vi.fn> {
  const agent = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  const postMessage = vi.fn();
  vi.stubGlobal("ReactNativeWebView", { postMessage });
  onTestFinished(() => {
    agent.mockRestore();
    vi.unstubAllGlobals();
  });
  return postMessage;
}

test("a file-only share stages its file and acknowledges only when the new session starts", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-file-only");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  deliverSharedFile("/new", "file-only-share", "", {
    name: "notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByTestId("attachment-file");
  expect(screen.getByText("notes.txt")).toBeTruthy();
  const fileOnlyTile = completionDraft("/tmp/share-file-only").attachments.getState().items[0];
  expect(completionDraft("/tmp/share-file-only").fields.getState()).toMatchObject({
    pendingShares: [
      { id: "file-only-share", text: null, start: null, stagedIds: [fileOnlyTile?.stagedId], filesBrought: 1 },
    ],
  });
  expect(sharePlacedMessages(postMessage)).toEqual([]);

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  await act(async () => started.resolve(startResponse("local:abc123")));
  await waitFor(() =>
    expect(sharePlacedMessages(postMessage)).toEqual([{ type: "sharePlaced", path: "/new", id: "file-only-share" }]),
  );
  expect(pendingShareIds(completionDraft("/tmp/share-file-only"))).toEqual([]);
});

test("two staged file shares each get acknowledged when the new session starts", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-two-files");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  deliverSharedFile("/new", "first-file-share", "", {
    name: "first.txt",
    mediaType: "text/plain",
    data: btoa("first bytes"),
  });
  await screen.findByText("first.txt");
  deliverSharedFile("/new", "second-file-share", "", {
    name: "second.txt",
    mediaType: "text/plain",
    data: btoa("second bytes"),
  });
  await screen.findByText("second.txt");

  const draft = completionDraft("/tmp/share-two-files");
  await waitFor(() => expect(draft.attachments.getState().items.every((item) => !item.pending)).toBe(true));
  expect(draft.attachments.getState().items.map((item) => item.name)).toEqual(["first.txt", "second.txt"]);

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  await act(async () => started.resolve(startResponse("local:two-shares")));
  await waitFor(() =>
    expect(sharePlacedMessages(postMessage)).toEqual([
      { type: "sharePlaced", path: "/new", id: "first-file-share" },
      { type: "sharePlaced", path: "/new", id: "second-file-share" },
    ]),
  );
});

test("two staged text shares each get acknowledged when the new session starts", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-two-texts");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  for (const share of [
    { id: "first-text-share", text: "first-caption" },
    { id: "second-text-share", text: "second-caption" },
  ])
    act(() =>
      window.dispatchEvent(
        new MessageEvent("message", { data: JSON.stringify({ type: "shareText", path: "/new", ...share }) }),
      ),
    );
  const draft = completionDraft("/tmp/share-two-texts");
  await waitFor(() => expect(pendingShareIds(draft)).toEqual(["first-text-share", "second-text-share"]));

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  await act(async () => started.resolve(startResponse("local:two-texts")));
  await waitFor(() =>
    expect(sharePlacedMessages(postMessage)).toEqual([
      { type: "sharePlaced", path: "/new", id: "first-text-share" },
      { type: "sharePlaced", path: "/new", id: "second-text-share" },
    ]),
  );
});

// A newline-ended caption must reach the launch byte for byte, and the
// separator a later block inserts may replace only the whitespace it trimmed.
test("a newline-ended caption reaches the launch verbatim and still travels with a later caption", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-verbatim-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  act(() =>
    window.dispatchEvent(
      new MessageEvent("message", {
        data: JSON.stringify({ type: "shareText", path: "/new", id: "verbatim-caption", text: "single line\n" }),
      }),
    ),
  );
  const launched = completionDraft("/tmp/share-verbatim-a");
  await waitFor(() => expect(pendingShareIds(launched)).toEqual(["verbatim-caption"]));

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    input: [{ type: "text", text: "single line\n" }],
  });
  await act(async () => started.resolve(startResponse("local:verbatim")));
  await waitFor(() =>
    expect(sharePlacedMessages(postMessage)).toEqual([{ type: "sharePlaced", path: "/new", id: "verbatim-caption" }]),
  );

  await visitSpawnURL("/new?dir=/tmp/share-verbatim-b");
  await visitSpawnURL("/new?dir=/tmp/share-verbatim-a");
  for (const share of [
    { type: "shareText", path: "/new", id: "newline-caption", text: "first line\n" },
    { type: "shareText", path: "/new", id: "later-caption", text: "second line" },
  ]) {
    act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  }
  const projectA = completionDraft("/tmp/share-verbatim-a");
  await waitFor(() => expect(pendingShareIds(projectA)).toEqual(["newline-caption", "later-caption"]));
  expect(projectA.fields.getState().prompt).toBe("first line\n\nsecond line");

  await setWorkingDir(user, "/tmp/share-verbatim-b");
  await settled();

  const projectB = completionDraft("/tmp/share-verbatim-b");
  expect(projectB.fields.getState().prompt).toBe("first line\n\nsecond line");
  expect(pendingShareIds(projectB)).toEqual(["newline-caption", "later-caption"]);
  expect(projectA.fields.getState().prompt.endsWith("first line\n\nsecond line")).toBe(false);
});

test("a carried caption keeps its final newline in the launch prompt", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-final-newline-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();
  await visitSpawnURL("/new?dir=/tmp/share-final-newline-b");
  await visitSpawnURL("/new?dir=/tmp/share-final-newline-a");

  act(() =>
    window.dispatchEvent(
      new MessageEvent("message", {
        data: JSON.stringify({ type: "shareText", path: "/new", id: "final-newline", text: "carried line\n" }),
      }),
    ),
  );
  const projectA = completionDraft("/tmp/share-final-newline-a");
  await waitFor(() => expect(pendingShareIds(projectA)).toEqual(["final-newline"]));

  await setWorkingDir(user, "/tmp/share-final-newline-b");
  await settled();

  const projectB = completionDraft("/tmp/share-final-newline-b");
  expect(projectB.fields.getState().prompt).toBe("carried line\n");
  expect(pendingShareIds(projectB)).toEqual(["final-newline"]);

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    input: [{ type: "text", text: "carried line\n" }],
  });
  await act(async () => started.resolve(startResponse("local:final-newline")));
  await waitFor(() =>
    expect(sharePlacedMessages(postMessage)).toEqual([{ type: "sharePlaced", path: "/new", id: "final-newline" }]),
  );
});

test("an edit before a caption's final newline still moves with the draft", async () => {
  stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-edited-caption-a");
  renderSpawn(readyClient());
  await settled();
  await visitSpawnURL("/new?dir=/tmp/share-edited-caption-b");
  await visitSpawnURL("/new?dir=/tmp/share-edited-caption-a");

  act(() =>
    window.dispatchEvent(
      new MessageEvent("message", {
        data: JSON.stringify({ type: "shareText", path: "/new", id: "edited-caption", text: "Capture logs\n" }),
      }),
    ),
  );
  const projectA = completionDraft("/tmp/share-edited-caption-a");
  await waitFor(() => expect(pendingShareIds(projectA)).toEqual(["edited-caption"]));
  insertEditorTextAt(promptField(), "Capture logs".length, " for the failed build");
  expect(projectA.fields.getState().prompt).toBe("Capture logs for the failed build\n");

  await setWorkingDir(user, "/tmp/share-edited-caption-b");
  await settled();

  const projectB = completionDraft("/tmp/share-edited-caption-b");
  expect(projectB.fields.getState().prompt).toBe("Capture logs for the failed build\n");
  expect(pendingShareIds(projectB)).toEqual(["edited-caption"]);
});

test("an edited caption still travels after it was carried once", async () => {
  stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-stale-range-a");
  renderSpawn(readyClient());
  await settled();
  for (const dir of ["/tmp/share-stale-range-b", "/tmp/share-stale-range-c"]) await visitSpawnURL(`/new?dir=${dir}`);
  await visitSpawnURL("/new?dir=/tmp/share-stale-range-a");

  for (const share of [
    { type: "shareText", path: "/new", id: "blank-ended", text: "first block\n\n" },
    { type: "shareText", path: "/new", id: "edited-second", text: "second block" },
  ])
    act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  const projectA = completionDraft("/tmp/share-stale-range-a");
  await waitFor(() => expect(pendingShareIds(projectA)).toEqual(["blank-ended", "edited-second"]));
  insertEditorTextAt(promptField(), projectA.fields.getState().prompt.length, " more");

  await setWorkingDir(user, "/tmp/share-stale-range-b");
  await settled();
  const projectB = completionDraft("/tmp/share-stale-range-b");
  expect(projectB.fields.getState().prompt).toContain("first block");
  expect(projectB.fields.getState().prompt).toContain("second block");
  expect(pendingShareIds(projectB)).toEqual(["blank-ended", "edited-second"]);

  await setWorkingDir(user, "/tmp/share-stale-range-c");
  await settled();
  const projectC = completionDraft("/tmp/share-stale-range-c");
  expect(projectC.fields.getState().prompt).toContain("first block");
  expect(projectC.fields.getState().prompt).toContain("second block");
  expect(pendingShareIds(projectC)).toEqual(["blank-ended", "edited-second"]);
});

test("a hard-broken caption still travels with the caption after it", async () => {
  stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-hardbreak-a");
  renderSpawn(readyClient());
  await settled();
  await visitSpawnURL("/new?dir=/tmp/share-hardbreak-b");
  await visitSpawnURL("/new?dir=/tmp/share-hardbreak-a");

  for (const share of [
    { type: "shareText", path: "/new", id: "hardbreak-caption", text: "first line  \n" },
    { type: "shareText", path: "/new", id: "after-break", text: "second line" },
  ])
    act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));

  const projectA = completionDraft("/tmp/share-hardbreak-a");
  await waitFor(() => expect(pendingShareIds(projectA)).toEqual(["hardbreak-caption", "after-break"]));

  await setWorkingDir(user, "/tmp/share-hardbreak-b");
  await settled();

  const projectB = completionDraft("/tmp/share-hardbreak-b");
  expect(projectB.fields.getState().prompt).toContain("first line");
  expect(projectB.fields.getState().prompt).toContain("second line");
  expect(pendingShareIds(projectB)).toEqual(["hardbreak-caption", "after-break"]);
});

test("deleting one of two staged captions detaches both from redelivery", async () => {
  stubIPhoneHost();
  window.history.pushState({}, "", "/new?dir=/tmp/share-two-detached");
  renderSpawn(readyClient());
  await settled();

  const first = { type: "shareText", path: "/new", id: "detached-first", text: "first-caption" };
  const second = { type: "shareText", path: "/new", id: "detached-second", text: "second-caption" };
  for (const share of [first, second])
    act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(share) })));
  const draft = completionDraft("/tmp/share-two-detached");
  expect(pendingShareIds(draft)).toEqual([first.id, second.id]);

  // Each caption is deleted in its own edit, so each detach is recorded
  // separately: the second must not overwrite the first's receipt.
  for (const text of [first.text, second.text]) {
    const start = promptField().textContent?.indexOf(text) ?? -1;
    insertEditorTextAt(promptField(), start, "", start + text.length);
  }
  expect(promptField().textContent).not.toContain(first.text);
  expect(promptField().textContent).not.toContain(second.text);
  expect(pendingShareIds(draft)).toEqual([]);

  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(first) })));
  expect(pendingShareIds(draft)).toEqual([]);
  expect(promptField().textContent).not.toContain(first.text);
});

// A launch empties the attachment store and restarts marker numbering at 1, so
// a later attachment can carry the number a removed share tile had. The share
// must not take that reuse as its own placement.
test("an attachment that reuses a removed share tile's marker does not acknowledge the share", async () => {
  installCanvasStubs();
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-marker-reuse");
  const started = deferred<ThreadStartResponse>();
  const secondStart = deferred<ThreadStartResponse>();
  let startCount = 0;
  const fake = readyClient((f) =>
    f.on("thread/start", () => (++startCount === 1 ? started.promise : secondStart.promise)),
  );
  renderSpawn(fake);
  await settled();

  deliverSharedFile("/new", "reused-marker-share", "", {
    name: "notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByText("notes.txt");
  await user.click(screen.getByRole("button", { name: "Remove notes.txt" }));
  await waitFor(() => expect(screen.queryByText("notes.txt")).toBeNull());

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  await act(async () => started.resolve(startResponse("local:marker-reuse")));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Amarker-reuse"));
  expect(sharePlacedMessages(postMessage)).toEqual([]);

  await visitSpawnURL("/new?dir=/tmp/share-marker-reuse");
  const draft = completionDraft("/tmp/share-marker-reuse");
  expect(draft.attachments.getState().items).toEqual([]);
  act(() => pastePngInto(promptField(), "late.png"));
  await screen.findByRole("button", { name: "View late.png" });
  expect(draft.attachments.getState().items.map((item) => item.marker)).toEqual([1]);

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(2));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  await act(async () => secondStart.resolve(startResponse("local:marker-reuse-2")));
  await settled();
  expect(sharePlacedMessages(postMessage)).toEqual([]);
});

// A tile can leave through the store's bulk removal - the path a clear-all and
// applySpawnURL take - without ever running the tile's own remove handler, and
// the emptied store restarts numbering. The receipt stays keyed to the tile's
// identity there too, so the new tile that reuses its marker cannot stand in
// for the file the session never received.
test("a share survives a bulk removal and a new tile reusing its marker", async () => {
  installCanvasStubs();
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-bulk-removal");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  deliverSharedFile("/new", "bulk-removed-share", "", {
    name: "gone.txt",
    mediaType: "text/plain",
    data: btoa("gone bytes"),
  });
  await screen.findByText("gone.txt");
  const draft = completionDraft("/tmp/share-bulk-removal");
  const removedTile = draft.attachments.getState().items[0];
  expect(removedTile?.marker).toBe(1);

  act(() => removeAttachmentsByStagedId(draft.attachments, new Set([removedTile?.stagedId ?? ""])));
  const removedText = "[file 1]";
  const removedStart = promptField().textContent?.indexOf(removedText) ?? -1;
  insertEditorTextAt(promptField(), removedStart, "", removedStart + removedText.length);
  await waitFor(() => expect(draft.attachments.getState().items).toEqual([]));
  expect(draft.fields.getState()).toMatchObject({
    pendingShares: [{ id: "bulk-removed-share", stagedIds: [removedTile?.stagedId], filesBrought: 1 }],
  });

  act(() => pastePngInto(promptField(), "late.png"));
  await screen.findByRole("button", { name: "View late.png" });
  // The emptied store restarted numbering, so the unrelated tile holds the
  // number the removed share tile had.
  expect(draft.attachments.getState().items.map((item) => item.marker)).toEqual([1]);

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  await act(async () => started.resolve(startResponse("local:bulk-removed")));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Abulk-removed"));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  expect(pendingShareIds(draft)).toEqual(["bulk-removed-share"]);
});

// A carry renumbers every tile it moves against the destination's own, so the
// receipt has to follow the tile's identity rather than its number. It also
// keeps the identity of a tile that left before the move, so the launch cannot
// report placement for the subset that survived.
test("a carried share keeps the identity of every tile it brought", async () => {
  installCanvasStubs();
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-receipt-b");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  act(() => pastePngInto(promptField(), "already-here.png"));
  await screen.findByRole("button", { name: "View already-here.png" });
  const projectB = completionDraft("/tmp/share-receipt-b");
  expect(projectB.attachments.getState().items.map((item) => item.marker)).toEqual([1]);

  await visitSpawnURL("/new?dir=/tmp/share-receipt-a");
  deliverSharedFiles("/new", "carried-receipt-share", "", [
    { name: "kept.txt", mediaType: "text/plain", data: btoa("kept bytes") },
    { name: "removed.txt", mediaType: "text/plain", data: btoa("removed bytes") },
  ]);
  await screen.findByText("kept.txt");
  const projectA = completionDraft("/tmp/share-receipt-a");
  await waitFor(() => expect(projectA.attachments.getState().items.every((item) => !item.pending)).toBe(true));
  const keptTile = projectA.attachments.getState().items.find((item) => item.name === "kept.txt");
  const removedTile = projectA.attachments.getState().items.find((item) => item.name === "removed.txt");

  act(() => removeAttachmentsByStagedId(projectA.attachments, new Set([removedTile?.stagedId ?? ""])));
  const removedText = "[file 2]";
  const removedStart = promptField().textContent?.indexOf(removedText) ?? -1;
  insertEditorTextAt(promptField(), removedStart, "", removedStart + removedText.length);

  await setWorkingDir(user, "/tmp/share-receipt-b");
  await settled();

  const carriedTile = projectB.attachments.getState().items.find((item) => item.name === "kept.txt");
  expect(carriedTile?.marker).toBe(2);
  expect(carriedTile?.stagedId).toBe(keptTile?.stagedId);
  expect(projectB.fields.getState()).toMatchObject({
    pendingShares: [
      {
        id: "carried-receipt-share",
        stagedIds: [keptTile?.stagedId, removedTile?.stagedId],
        filesBrought: 2,
      },
    ],
  });

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  await act(async () => started.resolve(startResponse("local:carried-receipt")));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Acarried-receipt"));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  expect(pendingShareIds(projectB)).toEqual(["carried-receipt-share"]);
});

// A tile removed from a two-file share still means the share is not fully
// placed, so the carry must not report completeness it no longer has: the App
// Group copy of the removed file would be deleted with the surviving one.
test("a carried share that lost one of its tiles is not acknowledged as complete", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-partial-carry-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();
  await visitSpawnURL("/new?dir=/tmp/share-partial-carry-b");
  const projectB = completionDraft("/tmp/share-partial-carry-b");
  await visitSpawnURL("/new?dir=/tmp/share-partial-carry-a");

  deliverSharedFiles("/new", "partial-carry-share", "", [
    { name: "kept.txt", mediaType: "text/plain", data: btoa("kept bytes") },
    { name: "dropped.txt", mediaType: "text/plain", data: btoa("dropped bytes") },
  ]);
  await screen.findByText("kept.txt");
  const projectA = completionDraft("/tmp/share-partial-carry-a");
  await waitFor(() => expect(projectA.attachments.getState().items.every((item) => !item.pending)).toBe(true));
  const droppedTile = projectA.attachments.getState().items.find((item) => item.name === "dropped.txt");

  await user.click(screen.getByRole("button", { name: "Remove dropped.txt" }));
  await waitFor(() => expect(screen.queryByText("dropped.txt")).toBeNull());

  await setWorkingDir(user, "/tmp/share-partial-carry-b");
  await settled();
  const partialTile = projectB.attachments.getState().items.find((item) => item.name === "kept.txt");

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  await act(async () => started.resolve(startResponse("local:partial-carry")));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Apartial-carry"));
  // The dropped tile never rides the launch, so the share is not placed and
  // its App Group copy survives instead of being deleted with the survivor.
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  expect(pendingShareIds(projectA)).toEqual([]);
  expect(projectB.fields.getState().pendingShares).toMatchObject([
    {
      id: "partial-carry-share",
      stagedIds: [partialTile?.stagedId, droppedTile?.stagedId],
      filesBrought: 2,
    },
  ]);
});

// A caption-only share is still carried when the file share beside it has no
// tile left to move: one share without a tile must not strand another's text.
test("a caption-only share travels beside a file share with no tile left", async () => {
  stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-tileless-a");
  renderSpawn(readyClient());
  await settled();
  await visitSpawnURL("/new?dir=/tmp/share-tileless-b");
  const projectB = completionDraft("/tmp/share-tileless-b");
  await visitSpawnURL("/new?dir=/tmp/share-tileless-a");

  deliverSharedFile("/new", "tileless-file-share", "", {
    name: "gone.txt",
    mediaType: "text/plain",
    data: btoa("gone bytes"),
  });
  await screen.findByText("gone.txt");
  const caption = { type: "shareText", path: "/new", id: "travelling-caption", text: "travelling-caption" };
  act(() => window.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(caption) })));
  const projectA = completionDraft("/tmp/share-tileless-a");
  await waitFor(() => expect(projectA.attachments.getState().items.every((item) => !item.pending)).toBe(true));

  await user.click(screen.getByRole("button", { name: "Remove gone.txt" }));
  await waitFor(() => expect(screen.queryByText("gone.txt")).toBeNull());

  await setWorkingDir(user, "/tmp/share-tileless-b");
  await settled();

  expect(pendingShareIds(projectB)).toEqual(["travelling-caption"]);
  expect(projectB.fields.getState().prompt).toContain("travelling-caption");
});

// The share whose only tile was removed keeps a surviving caption, but it must
// still not be acknowledged: its App Group copy holds the file the launch drops.
test("a carried share that lost its only tile is not acknowledged from its caption", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-lost-tile-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();
  await visitSpawnURL("/new?dir=/tmp/share-lost-tile-b");
  const projectB = completionDraft("/tmp/share-lost-tile-b");
  await visitSpawnURL("/new?dir=/tmp/share-lost-tile-a");

  deliverSharedFile("/new", "lost-tile-share", "caption-a", {
    name: "a.txt",
    mediaType: "text/plain",
    data: btoa("a bytes"),
  });
  await screen.findByText("a.txt");
  deliverSharedFile("/new", "kept-tile-share", "", {
    name: "b.txt",
    mediaType: "text/plain",
    data: btoa("b bytes"),
  });
  await screen.findByText("b.txt");
  const projectA = completionDraft("/tmp/share-lost-tile-a");
  await waitFor(() => expect(projectA.attachments.getState().items.every((item) => !item.pending)).toBe(true));
  const lostTile = projectA.attachments.getState().items.find((item) => item.name === "a.txt");

  await user.click(screen.getByRole("button", { name: "Remove a.txt" }));
  await waitFor(() => expect(screen.queryByText("a.txt")).toBeNull());

  await setWorkingDir(user, "/tmp/share-lost-tile-b");
  await settled();

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  await act(async () => started.resolve(startResponse("local:lost-tile")));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Alost-tile"));
  expect(sharePlacedMessages(postMessage)).toEqual([{ type: "sharePlaced", path: "/new", id: "kept-tile-share" }]);
  expect(projectB.fields.getState().pendingShares).toMatchObject([
    { id: "lost-tile-share", stagedIds: [lostTile?.stagedId], filesBrought: 1 },
  ]);
});

test("a text-and-file share stages both and acknowledges the share only when the new session starts", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-with-text");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  deliverSharedFile("/new", "text-file-share", "extension-content", {
    name: "notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByTestId("attachment-file");
  expect(promptField().textContent).toContain("extension-content");
  expect(screen.getByText("notes.txt")).toBeTruthy();
  const textFileTile = completionDraft("/tmp/share-with-text").attachments.getState().items[0];
  expect(completionDraft("/tmp/share-with-text").fields.getState()).toMatchObject({
    pendingShares: [
      { id: "text-file-share", text: "extension-content", stagedIds: [textFileTile?.stagedId], filesBrought: 1 },
    ],
  });
  expect(sharePlacedMessages(postMessage)).toEqual([]);

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  await act(async () => started.resolve(startResponse("local:def456")));
  await waitFor(() =>
    expect(sharePlacedMessages(postMessage)).toEqual([{ type: "sharePlaced", path: "/new", id: "text-file-share" }]),
  );
});

test("a share whose file was removed is not acknowledged when the launch carries an unrelated file", async () => {
  installCanvasStubs();
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-file-removed");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  deliverSharedFile("/new", "removed-file-share", "extension-content", {
    name: "notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByTestId("attachment-file");
  const draft = completionDraft("/tmp/share-file-removed");
  const removedTile = draft.attachments.getState().items[0];
  expect(draft.fields.getState()).toMatchObject({
    pendingShares: [{ id: "removed-file-share", stagedIds: [removedTile?.stagedId], filesBrought: 1 }],
  });

  await user.click(screen.getByRole("button", { name: "Remove notes.txt" }));
  await waitFor(() => expect(screen.queryByTestId("attachment-file")).toBeNull());
  expect(promptField().textContent).not.toContain("[file 1]");
  await act(async () => pastePngInto(promptField(), "unrelated.png"));
  await screen.findByRole("button", { name: "View unrelated.png" });
  expect(pendingShareIds(draft)).toEqual(["removed-file-share"]);

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  await act(async () => started.resolve(startResponse("local:removed-file")));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aremoved-file"));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
});

test("deleting a file share's caption keeps the share and its markers across a project switch", async () => {
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-caption-a");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();
  await visitSpawnURL("/new?dir=/tmp/share-caption-b");
  const projectB = completionDraft("/tmp/share-caption-b");
  await visitSpawnURL("/new?dir=/tmp/share-caption-a");

  deliverSharedFile("/new", "caption-share", "extension-content", {
    name: "notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByTestId("attachment-file");
  const projectA = completionDraft("/tmp/share-caption-a");
  const shareStart = promptField().textContent?.indexOf("extension-content") ?? -1;
  expect(shareStart).toBeGreaterThan(0);
  expect(projectA.fields.getState().pendingShares[0]?.start).toBe(shareStart);
  insertEditorTextAt(promptField(), shareStart, "replacement-prose", shareStart + "extension-content".length);
  expect(promptField().textContent).toContain("[file 1]");
  expect(promptField().textContent).toContain("replacement-prose");
  expect(promptField().textContent).not.toContain("extension-content");
  const captionTile = projectA.attachments.getState().items[0];
  expect(projectA.fields.getState()).toMatchObject({
    pendingShares: [
      { id: "caption-share", text: null, start: null, stagedIds: [captionTile?.stagedId], filesBrought: 1 },
    ],
  });
  expect(sharePlacedMessages(postMessage)).toEqual([]);

  await setWorkingDir(user, "/tmp/share-caption-b");
  expect(projectA.fields.getState()).toMatchObject({ pendingShares: [] });
  expect(projectB.fields.getState()).toMatchObject({
    pendingShares: [
      {
        id: "caption-share",
        text: null,
        start: null,
        stagedIds: [projectB.attachments.getState().items[0]?.stagedId],
        filesBrought: 1,
      },
    ],
  });

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  await act(async () => started.resolve(startResponse("local:caption-share")));
  await waitFor(() =>
    expect(sharePlacedMessages(postMessage)).toEqual([{ type: "sharePlaced", path: "/new", id: "caption-share" }]),
  );
});

test("a project switch carries a shared file into a draft that already holds an attachment", async () => {
  installCanvasStubs();
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/carry-occupied-b");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  act(() => pastePngInto(promptField(), "existing.png"));
  await screen.findByRole("button", { name: "View existing.png" });
  const projectB = completionDraft("/tmp/carry-occupied-b");
  expect(projectB.attachments.getState().items.map((item) => item.marker)).toEqual([1]);

  await visitSpawnURL("/new?dir=/tmp/carry-occupied-a");
  deliverSharedFile("/new", "occupied-share", "", {
    name: "shared-notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByText("shared-notes.txt");
  const projectA = completionDraft("/tmp/carry-occupied-a");
  await waitFor(() => expect(projectA.attachments.getState().items.every((item) => !item.pending)).toBe(true));
  const occupiedTile = projectA.attachments.getState().items[0];
  expect(projectA.fields.getState()).toMatchObject({
    pendingShares: [{ id: "occupied-share", stagedIds: [occupiedTile?.stagedId], filesBrought: 1 }],
  });

  await setWorkingDir(user, "/tmp/carry-occupied-b");
  await settled();

  expect(projectA.fields.getState()).toMatchObject({ pendingShares: [] });
  expect(projectA.attachments.getState().items).toEqual([]);
  const carriedTile = projectB.attachments.getState().items.find((item) => item.name === "shared-notes.txt");
  expect(projectB.fields.getState()).toMatchObject({
    pendingShares: [{ id: "occupied-share", stagedIds: [carriedTile?.stagedId], filesBrought: 1 }],
  });
  expect(projectB.attachments.getState().items.map(({ marker, name }) => ({ marker, name }))).toEqual([
    { marker: 1, name: "existing.png" },
    { marker: 2, name: "shared-notes.txt" },
  ]);
  expect(projectB.fields.getState().prompt).toContain("[image 1]");
  expect(projectB.fields.getState().prompt).toContain("[file 2]");
  expect(screen.getByRole("button", { name: "View existing.png" })).toBeTruthy();
  expect(screen.getByText("shared-notes.txt")).toBeTruthy();

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  await act(async () => started.resolve(startResponse("local:carry-occupied")));
  await waitFor(() =>
    expect(sharePlacedMessages(postMessage)).toEqual([{ type: "sharePlaced", path: "/new", id: "occupied-share" }]),
  );
});

test("a project switch keeps a shared file on its draft and says so when the destination is full", async () => {
  stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/carry-full-b");
  const fake = readyClient();
  renderSpawn(fake);
  await settled();

  const projectB = completionDraft("/tmp/carry-full-b");
  // The destination draft is already at the attachment cap before the share
  // arrives, so there is no room for the shared file's tile.
  const occupied = Array.from({ length: MAX_ATTACHMENTS }, (_, index) => ({
    marker: index + 1,
    name: `existing-${index + 1}.txt`,
    mediaType: "text/plain",
    kind: "file" as const,
    size: 3,
    pending: false,
  }));
  act(() => {
    projectB.attachments.setState({ items: occupied });
    projectB.attachments.getState().nextMarkerRef.current = MAX_ATTACHMENTS;
  });

  await visitSpawnURL("/new?dir=/tmp/carry-full-a");
  deliverSharedFile("/new", "full-share", "", {
    name: "shared-notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByText("shared-notes.txt");
  const projectA = completionDraft("/tmp/carry-full-a");
  await waitFor(() => expect(projectA.attachments.getState().items.every((item) => !item.pending)).toBe(true));

  await setWorkingDir(user, "/tmp/carry-full-b");
  await settled();

  expect(getToasts().some((toast) => toast.kind === "info" && toast.reason === "share-carry")).toBe(true);
  expect(projectB.attachments.getState().items.map((item) => item.marker)).toEqual(occupied.map((item) => item.marker));
  expect(projectB.fields.getState()).toMatchObject({ pendingShares: [] });
  const fullTile = projectA.attachments.getState().items[0];
  expect(projectA.fields.getState()).toMatchObject({
    pendingShares: [{ id: "full-share", stagedIds: [fullTile?.stagedId], filesBrought: 1 }],
  });
  expect(projectA.attachments.getState().items.map((item) => item.marker)).toEqual([1]);
});

test("a project switch keeps a pending shared image on its draft and says so", async () => {
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/carry-pending-a");
  renderSpawn(readyClient());
  await settled();

  const projectA = completionDraft("/tmp/carry-pending-a");
  // The tile the share staged while its encode is still in flight, plus a
  // caption-only share whose text has nowhere to wait for that encode.
  act(() => {
    projectA.fields.setState({
      prompt: "draft text\n\nshared caption",
      pendingShares: [
        { id: "caption-share", text: "shared caption", start: 12, stagedIds: [], filesBrought: 0 },
        { id: "pending-share", text: null, start: null, stagedIds: ["pending-share-tile"], filesBrought: 1 },
      ],
    });
    projectA.attachments.setState({
      items: [
        {
          marker: 1,
          stagedId: "pending-share-tile",
          name: "shared.png",
          mediaType: "image/png",
          kind: "image",
          pending: true,
        },
      ],
    });
    projectA.attachments.getState().nextMarkerRef.current = 1;
  });

  await setWorkingDir(user, "/tmp/carry-pending-b");
  await settled();

  expect(getToasts().some((toast) => toast.kind === "info" && toast.reason === "share-carry")).toBe(true);
  expect(projectA.fields.getState()).toMatchObject({
    pendingShares: [{ id: "pending-share", stagedIds: ["pending-share-tile"], filesBrought: 1 }],
  });
  expect(projectA.attachments.getState().items).toMatchObject([{ marker: 1, name: "shared.png", pending: true }]);
  const projectB = completionDraft("/tmp/carry-pending-b");
  // The pending file keeps its draft, but its caption's text is not a file:
  // leaving it behind would strand text the person already has in hand.
  expect(projectB.fields.getState()).toMatchObject({
    prompt: "shared caption",
    pendingShares: [{ id: "caption-share", text: "shared caption", stagedIds: [] }],
  });
  expect(projectB.attachments.getState().items).toEqual([]);
});

test("a file share appends its marker instead of inserting over the selected prompt text", async () => {
  stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-selection");
  renderSpawn(readyClient());
  await settled();

  await fillPrompt(user, "keep this selected text");
  // Spawn's editor collapses a selection to its lower offset, so the pre-fix
  // ingest inserts the marker mid-text instead of deleting the selection.
  selectEditorText(promptField(), 10, 18);
  deliverSharedFile("/new", "selection-share", "", {
    name: "notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByTestId("attachment-file");
  expect(promptField().textContent).toBe("keep this selected text[file 1]");
});

test("a file share with a post-admission file failure is not acknowledged on launch", async () => {
  const agent = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  const postMessage = vi.fn();
  vi.stubGlobal("ReactNativeWebView", { postMessage });
  const realSnapshotBlob = AttachmentHydration.snapshotBlob;
  vi.spyOn(AttachmentHydration, "snapshotBlob").mockImplementation(async (source, mediaType) =>
    (source as File).name === "bad.txt" ? Promise.reject(new Error("unreadable")) : realSnapshotBlob(source, mediaType),
  );
  onTestFinished(() => {
    agent.mockRestore();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/share-partial");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  deliverSharedFiles("/new", "partial-share", "", [
    { name: "good.txt", mediaType: "text/plain", data: btoa("good bytes") },
    { name: "bad.txt", mediaType: "text/plain", data: btoa("bad bytes") },
  ]);
  const draft = completionDraft("/tmp/share-partial");
  await waitFor(() => expect(draft.attachments.getState().items).toHaveLength(1));
  await waitFor(() => expect(draft.attachments.getState().items.every((item) => !item.pending)).toBe(true));

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  await act(async () => started.resolve(startResponse("local:partial-share")));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Apartial-share"));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
});

test("prompt prefill detaches a file share's tile while keeping an unrelated attachment", async () => {
  installCanvasStubs();
  const postMessage = stubIPhoneHost();
  const user = setupUser();
  window.history.pushState({}, "", "/new?dir=/tmp/prefill-detach");
  const started = deferred<ThreadStartResponse>();
  const fake = readyClient((f) => f.on("thread/start", () => started.promise));
  renderSpawn(fake);
  await settled();

  act(() => pastePngInto(promptField(), "unrelated.png"));
  await screen.findByRole("button", { name: "View unrelated.png" });
  deliverSharedFile("/new", "detach-share", "extension-content", {
    name: "shared-notes.txt",
    mediaType: "text/plain",
    data: btoa("shared bytes"),
  });
  await screen.findByText("shared-notes.txt");
  const draft = completionDraft("/tmp/prefill-detach");
  await waitFor(() => expect(draft.attachments.getState().items.every((item) => !item.pending)).toBe(true));
  const sharedTile = draft.attachments.getState().items.find((item) => item.name === "shared-notes.txt");
  expect(draft.fields.getState().pendingShares.map((share) => share.stagedIds)).toEqual([[sharedTile?.stagedId]]);

  await visitSpawnURL("/new?dir=/tmp/prefill-detach&prompt=replacement-task");

  expect(draft.fields.getState().prompt).toBe("replacement-task");
  expect(draft.attachments.getState().items.map(({ marker, name }) => ({ marker, name }))).toEqual([
    { marker: 1, name: "unrelated.png" },
  ]);
  expect(screen.queryByText("shared-notes.txt")).toBeNull();

  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  const params = fake.calls.find((call) => call.method === "thread/start")?.params as
    | { input: Array<{ type: string }> }
    | undefined;
  expect(params?.input.filter((item) => item.type === "image")).toHaveLength(1);
  expect(params?.input.filter((item) => item.type === "file")).toHaveLength(0);
  expect(sharePlacedMessages(postMessage)).toEqual([]);
  await act(async () => started.resolve(startResponse("local:detach-share")));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Adetach-share"));
  expect(sharePlacedMessages(postMessage)).toEqual([]);
});
