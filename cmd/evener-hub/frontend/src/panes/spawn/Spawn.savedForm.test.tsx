import "fake-indexeddb/auto";
import "../session/testing/editorGeometry";
import type { HostRequestParams, SignInEntry, ThreadStartParams, ThreadStartResponse } from "@evener/appwire-client";
import { RequestTimeoutError, WireError } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { beforeEach, expect, onTestFinished, test, vi } from "vitest";
import { ClientProvider } from "../../shell/clientContext";
import * as pageReload from "../../shell/pageReload";
import { connectionStore } from "../../stores/connection";
import { requestResult } from "../../stores/idbConnection";
import { resetNavigationStoreForTests } from "../../stores/navigation/store";
import { insertEditorTextAt, replaceEditorText, selectEditorText } from "../session/testing/editor";
import { SignInsCard } from "../settings/sections/signIns";
import { readAttachmentBytes, SPAWN_DRAFT_PREFIX, savedDrafts } from "./spawnDraftStorage";
import { resetSpawnDraftsForTests, selectSpawnDirectory, spawnDraftsStore, updateSpawnPrompt } from "./spawnDrafts";
import {
  chooseHost,
  effortControl,
  expectResolvedDefaultModel,
  expectWorkingDir,
  installCanvasStubs,
  installSpawnTestHooks,
  modelValue,
  pastePngInto,
  pasteTextInto,
  pickModel,
  promptField,
  readyClient,
  renderSpawn,
  routedDiscoveryDefault,
  seedSources,
  selectedHost,
  settled,
  setupUser,
  setWorkingDir,
  startResponse,
  visitSpawnURL,
} from "./spawnTestUtils";

installSpawnTestHooks();

const cloneValue = structuredClone;
const CWD = "/tmp/saved-form";
const HOSTS = [
  { id: "local", label: "Local", kind: "local", online: true, threadStartIdempotency: true },
  { id: "buildbox", label: "buildbox", kind: "appwire", online: true, threadStartIdempotency: true },
];

beforeEach(() => {
  // fake-indexeddb stores a structured clone, and Node's clone empties jsdom's
  // Blob where a browser's keeps its bytes.
  vi.stubGlobal("structuredClone", (value: unknown) => (value instanceof Blob ? value : cloneValue(value)));
  sessionStorage.clear();
  globalThis.indexedDB = new IDBFactory();
  window.history.pushState({}, "", `/new?dir=${CWD}`);
});

function capableClient(configure?: (fake: FakeClient) => void): FakeClient {
  return readyClient((fake) => {
    const init = fake.initializeResult;
    if (!init) throw new Error("missing initializeResult");
    fake.scriptHandshake({ ...init, features: { ...init.features, threadStartIdempotency: true } });
    configure?.(fake);
  });
}

async function openForm(client: FakeClient): Promise<void> {
  renderSpawn(client);
  await settled();
}

/** The page goes, and with it everything held in memory; the tab stays. */
async function reload(client: FakeClient): Promise<void> {
  cleanup();
  resetSpawnDraftsForTests();
  await openForm(client);
}

/** The tab goes too. */
async function openInNewTab(client: FakeClient, url = "/new"): Promise<void> {
  sessionStorage.clear();
  window.history.pushState({}, "", url);
  await reload(client);
}

async function pressStart(): Promise<void> {
  const start = screen.getByTestId<HTMLButtonElement>("spawn-submit");
  await waitFor(() => expect(start.disabled).toBe(false));
  await act(async () => fireEvent.click(start));
}

function starts(client: FakeClient): ThreadStartParams[] {
  return client.calls.filter((call) => call.method === "thread/start").map((call) => call.params as ThreadStartParams);
}

function draft() {
  const current = spawnDraftsStore.getState().current;
  if (!current) throw new Error("no form is open");
  return current;
}

function type(text: string): void {
  act(() => replaceEditorText(promptField(), text));
}

async function pastePicture(): Promise<void> {
  installCanvasStubs();
  act(() => pastePngInto(promptField()));
  await waitFor(() =>
    expect(
      draft()
        .attachments.getState()
        .items.map((item) => item.pending),
    ).toEqual([false]),
  );
}

async function storedBytes(): Promise<number> {
  const ids = savedDrafts().flatMap((saved) => saved.attachments.map((item) => item.stagedId));
  return (await readAttachmentBytes(ids)).size;
}

const never = () => new Promise<ThreadStartResponse>(() => {});

test("a reload brings back the text, the picture, the machine, the folder and the model", async () => {
  const user = setupUser();
  seedSources(HOSTS);
  const client = capableClient();
  await openForm(client);
  await chooseHost("buildbox");
  await setWorkingDir(user, "/srv/project");
  await pickModel(user, "gpt-5", "openai/gpt-5");
  fireEvent.change(effortControl(), { target: { value: "high" } });
  type("keep these words");
  await pastePicture();
  const before = draft().fields.getState().prompt;
  const chosenModel = modelValue().textContent;
  await waitFor(async () => expect(await storedBytes()).toBe(1));

  await reload(client);
  expect(draft().fields.getState().prompt).toBe(before);
  expect(selectedHost()).toContain("buildbox");
  expectWorkingDir("/srv/project");
  expect(modelValue().textContent).toBe(chosenModel);
  expect((effortControl() as HTMLSelectElement).value).toBe("high");
  await waitFor(() =>
    expect(
      draft()
        .attachments.getState()
        .items.map((item) => item.pending),
    ).toEqual([false]),
  );
  expect(starts(client)).toHaveLength(0);

  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  const [params] = starts(client);
  expect(params).toMatchObject({ cwd: "/srv/project", source: "buildbox", reasoningEffort: "high" });
  expect(params?.model).toContain("gpt-5");
  expect(params?.input?.find((item) => item.type === "image")?.data).toBe(btoa("\x09\x09\x09"));
});

test("a project Manager scope survives reload and reaches the wire with both flags", async () => {
  const user = setupUser();
  const client = capableClient();
  await openForm(client);
  type("manage this project");
  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const panel = screen.getByTestId("spawn-advanced-options");
  const managerRole = within(panel).getByTestId("spawn-manager-role");
  const choices = within(within(managerRole).getByRole("radiogroup")).getAllByRole("radio");
  expect(choices).toHaveLength(3);
  await user.click(choices[2] as HTMLElement);
  expect(draft().fields.getState()).toMatchObject({ manager: true, projectManager: true });

  await reload(client);
  expect(draft().fields.getState()).toMatchObject({ manager: true, projectManager: true });
  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const restoredRole = within(screen.getByTestId("spawn-advanced-options")).getByTestId("spawn-manager-role");
  const restoredRadios = within(within(restoredRole).getByRole("radiogroup")).getAllByRole("radio");
  expect(restoredRadios).toHaveLength(3);
  expect(restoredRadios.map((radio) => radio.getAttribute("aria-checked"))).toEqual(["false", "false", "true"]);

  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  expect(starts(client)[0]).toMatchObject({ manager: true, projectManager: true });
});

test("a saved draft without a project scope restores the hub-wide Manager and sends only the Manager flag", async () => {
  const user = setupUser();
  const client = capableClient();
  await openForm(client);
  type("existing manager draft");
  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const panel = screen.getByTestId("spawn-advanced-options");
  const managerRole = within(panel).getByTestId("spawn-manager-role");
  const choices = within(within(managerRole).getByRole("radiogroup")).getAllByRole("radio");
  expect(choices).toHaveLength(3);
  await user.click(choices[1] as HTMLElement);
  expect(draft().fields.getState()).toMatchObject({ manager: true, projectManager: false });
  const saved = savedDrafts()[0];
  if (!saved) throw new Error("missing saved draft");
  const fields: Record<string, unknown> = { ...saved.fields };
  delete fields.projectManager;
  localStorage.setItem(`${SPAWN_DRAFT_PREFIX}${saved.id}`, JSON.stringify({ ...saved, fields }));

  await reload(client);
  expect(draft().fields.getState()).toMatchObject({ manager: true, projectManager: false });
  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const restoredRole = within(screen.getByTestId("spawn-advanced-options")).getByTestId("spawn-manager-role");
  const restoredRadios = within(within(restoredRole).getByRole("radiogroup")).getAllByRole("radio");
  expect(restoredRadios).toHaveLength(3);
  expect(restoredRadios.map((radio) => radio.getAttribute("aria-checked"))).toEqual(["false", "true", "false"]);
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  expect(starts(client)[0]?.manager).toBe(true);
  expect(starts(client)[0] !== undefined && "projectManager" in (starts(client)[0] ?? {})).toBe(false);
});

test("changing a reopened form's Manager scope starts under a new id", async () => {
  const user = setupUser();
  const answer = deferred<ThreadStartResponse>();
  const dying = capableClient((fake) => fake.on("thread/start", () => answer.promise));
  await openForm(dying);
  type("scope identity");
  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const firstPanel = screen.getByTestId("spawn-advanced-options");
  const firstRole = within(firstPanel).getByTestId("spawn-manager-role");
  const firstRadios = within(within(firstRole).getByRole("radiogroup")).getAllByRole("radio");
  expect(firstRadios).toHaveLength(3);
  await user.click(firstRadios[1] as HTMLElement);
  await pressStart();
  await waitFor(() => expect(starts(dying)).toHaveLength(1));
  const first = starts(dying)[0];
  expect(first?.clientMutationId).toBeTruthy();
  expect(first?.manager).toBe(true);
  expect(first !== undefined && "projectManager" in (first ?? {})).toBe(false);

  const next = capableClient();
  await reload(next);
  expect(draft().fields.getState()).toMatchObject({ manager: true, projectManager: false });
  await user.click(screen.getByTestId("spawn-advanced-summary"));
  const panel = screen.getByTestId("spawn-advanced-options");
  const role = within(panel).getByTestId("spawn-manager-role");
  const radios = within(within(role).getByRole("radiogroup")).getAllByRole("radio");
  expect(radios).toHaveLength(3);
  await user.click(radios[2] as HTMLElement);
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(next)[0]).toMatchObject({ manager: true, projectManager: true });
  expect(starts(next)[0]?.clientMutationId).toBeTruthy();
  expect(starts(next)[0]?.clientMutationId).not.toBe(first?.clientMutationId);
});

test("a new tab opens the form edited last, and a named folder opens its own", async () => {
  const client = capableClient();
  const clock = vi.spyOn(Date, "now");
  await openForm(client);
  clock.mockReturnValue(1000);
  type("older");
  await visitSpawnURL("/new?dir=/tmp/other-form");
  clock.mockReturnValue(2000);
  type("newer");
  clock.mockRestore();

  await openInNewTab(client);
  expectWorkingDir("/tmp/other-form");
  expect(draft().fields.getState().prompt).toBe("newer");
  await openInNewTab(client, `/new?dir=${CWD}`);
  expect(draft().fields.getState().prompt).toBe("older");
});

test("switching folders in one page keeps the shared prompt over another folder's saved form", async () => {
  const client = capableClient();
  await openForm(client);
  type("first folder prompt");
  await openInNewTab(client, "/new?dir=/tmp/other-form");
  type("other folder prompt");
  await openInNewTab(client, `/new?dir=${CWD}`);
  expect(draft().fields.getState().prompt).toBe("first folder prompt");

  await visitSpawnURL("/new?dir=/tmp/other-form");
  expectWorkingDir("/tmp/other-form");
  expect(draft().fields.getState().prompt).toBe("first folder prompt");
});

test("choosing a folder in the shared page leaves its hidden saved prompt in storage", async () => {
  seedSources(HOSTS);
  const client = capableClient();
  await openForm(client);
  await chooseHost("buildbox");
  type("hidden saved prompt");
  expect(savedDrafts().map((saved) => saved.fields.prompt)).toContain("hidden saved prompt");

  await openInNewTab(client, "/new?dir=/tmp/blank-shared-page");
  await visitSpawnURL(`/new?dir=${CWD}`);
  expect(draft().fields.getState().prompt).toBe("");
  await chooseHost("Local");

  const hidden = savedDrafts().find((saved) => saved.fields.prompt === "hidden saved prompt");
  expect(hidden?.fields.source).toBe("buildbox");
});

test("an unscoped form saves edits made after its first directory is assigned", async () => {
  const user = setupUser();
  const client = capableClient();
  window.history.pushState({}, "", "/new");
  await openForm(client);
  await setWorkingDir(user, "/tmp/first-directory-saves");
  type("typed after folder assignment");
  await pastePicture();

  expect(savedDrafts()).toMatchObject([
    {
      cwd: "/tmp/first-directory-saves",
      fields: { prompt: expect.stringContaining("typed after folder assignment") },
      attachments: [expect.objectContaining({ stagedId: expect.any(String) })],
    },
  ]);
});

test("a page that dies before the answer starts the same session on the next press", async () => {
  const dying = capableClient((fake) => {
    fake.on("evener/launch/resolve", () => ({
      effective: { model: "anthropic/claude-sonnet-4-5", modelFallbacks: ["openai/gpt-5"] },
      layers: {},
      provenance: {},
    }));
    fake.on("thread/start", never);
  });
  await openForm(dying);
  type("start me once");
  await waitFor(() => expectResolvedDefaultModel("anthropic/claude-sonnet-4-5"));
  await pressStart();
  await waitFor(() => expect(starts(dying)).toHaveLength(1));
  expect(starts(dying)[0]?.launchOverrides?.modelFallbacks).toEqual(["openai/gpt-5"]);

  // The hub's defaults have not loaded again when the person presses Start.
  const next = capableClient((fake) => fake.on("evener/launch/resolve", () => new Promise(() => {})));
  await reload(next);
  expect(starts(next)).toHaveLength(0);
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(dying)[0]?.clientMutationId).toBeTruthy();
  // The hub refuses a key that comes back with another request.
  expect(starts(next)[0]).toEqual(starts(dying)[0]);
  await waitFor(() => expect(savedDrafts()).toEqual([]));
});

test("an empty form keeps the key of its unanswered start", async () => {
  const dying = capableClient((fake) => fake.on("thread/start", never));
  await openForm(dying);
  await pressStart();
  await waitFor(() => expect(starts(dying)).toHaveLength(1));
  const next = capableClient();
  await reload(next);
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(next)[0]?.clientMutationId).toBe(starts(dying)[0]?.clientMutationId);
});

test("a reload keeps the doubt about the earlier press, so an unreachable host does not release its key", async () => {
  const dying = capableClient((fake) => fake.on("thread/start", never));
  await openForm(dying);
  type("maybe started");
  await pressStart();
  await waitFor(() => expect(starts(dying)).toHaveLength(1));
  let presses = 0;
  const next = capableClient((fake) =>
    fake.on("thread/start", () => {
      presses += 1;
      if (presses > 1) return startResponse("local:found");
      throw new WireError("host unreachable", -32014, {
        evenerErrorInfo: "sessionUnavailable",
        mutationOutcome: "notAccepted",
        retryDisposition: "none",
      });
    }),
  );
  await reload(next);
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(2));
  const key = starts(dying)[0]?.clientMutationId;
  expect(starts(next).map((params) => params.clientMutationId)).toEqual([key, key]);
});

test("a remote start keeps its key while the machines are still loading", async () => {
  seedSources(HOSTS);
  const dying = capableClient((fake) => fake.on("thread/start", never));
  await openForm(dying);
  await chooseHost("buildbox");
  type("remote once");
  await pressStart();
  await waitFor(() => expect(starts(dying)).toHaveLength(1));
  cleanup();
  resetNavigationStoreForTests();
  const next = capableClient();
  await reload(next);
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(next)[0]).toEqual(starts(dying)[0]);
});

test("an edit after the reload starts under a new key", async () => {
  const dying = capableClient((fake) => fake.on("thread/start", never));
  await openForm(dying);
  type("first");
  await pressStart();
  await waitFor(() => expect(starts(dying)).toHaveLength(1));
  const next = capableClient();
  await reload(next);
  type("second");
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(next)[0]?.clientMutationId).toBeTruthy();
  expect(starts(next)[0]?.clientMutationId).not.toBe(starts(dying)[0]?.clientMutationId);
});

test("leaving the form while Start fails keeps the message for the return", async () => {
  const answer = deferred<ThreadStartResponse>();
  let presses = 0;
  const client = capableClient((fake) =>
    fake.on("thread/start", () => {
      presses += 1;
      return presses === 1 ? answer.promise : startResponse("local:second-press");
    }),
  );
  await openForm(client);
  type("still here");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  await visitSpawnURL("/s/local%3Aother");
  cleanup();
  await act(async () => answer.reject(new Error("socket dropped")));

  window.history.pushState({}, "", "/new");
  await openForm(client);
  expect(draft().fields.getState().prompt).toBe("still here");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(2));
  expect(starts(client)[1]?.clientMutationId).toBe(starts(client)[0]?.clientMutationId);
});

test("an answer after leaving clears the saved form and stays off the screen", async () => {
  const answer = deferred<ThreadStartResponse>();
  const client = capableClient((fake) => fake.on("thread/start", () => answer.promise));
  await openForm(client);
  type("answered late");
  await pastePicture();
  await waitFor(async () => expect(await storedBytes()).toBe(1));
  const picture = savedDrafts()[0]?.attachments[0]?.stagedId ?? "";
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  await visitSpawnURL("/s/local%3Aother");
  cleanup();
  await act(async () => answer.resolve(startResponse("local:late")));
  await waitFor(() => expect(savedDrafts()).toEqual([]));
  await waitFor(async () => expect((await readAttachmentBytes([picture])).size).toBe(0));
  expect(window.location.pathname).toBe("/s/local%3Aother");

  await openInNewTab(client);
  expect(draft().fields.getState().prompt).toBe("");
});

test("an emptied form leaves nothing", async () => {
  const client = capableClient();
  await openForm(client);
  type("never mind");
  expect(savedDrafts()).toHaveLength(1);
  act(() => updateSpawnPrompt(draft(), ""));
  expect(savedDrafts()).toEqual([]);
});

test("starting a shared prompt clears saved copies in other folders", async () => {
  const client = capableClient();
  window.history.pushState({}, "", "/new?dir=/tmp/shared-copy-a");
  await openForm(client);
  type("sent from the shared composer");
  await pastePicture();
  await waitFor(async () => expect(await storedBytes()).toBe(1));
  const prompt = draft().fields.getState().prompt;

  await visitSpawnURL("/new?dir=/tmp/shared-copy-b");
  expect(draft().fields.getState().prompt).toBe(prompt);
  await pressStart();
  await waitFor(() => expect(savedDrafts()).toEqual([]));
  await waitFor(async () => expect(await storedBytes()).toBe(0));

  await openInNewTab(client, "/new?dir=/tmp/shared-copy-a");
  expect(draft().fields.getState().prompt).toBe("");
});

test("starting a saved prompt leaves another folder's independent copy of the same text", async () => {
  const client = capableClient();
  await openInNewTab(client, "/new?dir=/tmp/independent-copy-a");
  type("same saved message");
  await openInNewTab(client, "/new?dir=/tmp/independent-copy-b");
  type("same saved message");

  await openInNewTab(client, "/new?dir=/tmp/independent-copy-a");
  expect(draft().fields.getState().prompt).toBe("same saved message");
  await pressStart();
  await waitFor(() =>
    expect(savedDrafts().map((saved) => ({ cwd: saved.cwd, prompt: saved.fields.prompt }))).toEqual([
      { cwd: "/tmp/independent-copy-b", prompt: "same saved message" },
    ]),
  );
});

test("starting a form whose duplicate skill lost one occurrence leaves an earlier folder's saved copy", async () => {
  const user = setupUser();
  const client = capableClient();
  window.history.pushState({}, "", "/new?dir=/tmp/skill-occurrence-a");
  await openForm(client);
  act(() =>
    draft().fields.setState({
      prompt: "/same and /same",
      skillNames: ["same"],
      mentions: [
        { kind: "skill", name: "same", offset: 0 },
        { kind: "skill", name: "same", offset: 10 },
      ],
    }),
  );
  await waitFor(() => expect(savedDrafts().some((saved) => saved.cwd === "/tmp/skill-occurrence-a")).toBe(true));

  await visitSpawnURL("/new?dir=/tmp/skill-occurrence-b");
  selectEditorText(promptField(), 0, 5);
  await user.paste("/same");
  expect(draft().fields.getState()).toMatchObject({
    prompt: "/same and /same",
    skillNames: ["same"],
    mentions: [{ kind: "skill", name: "same", offset: 10 }],
  });

  await pressStart();
  await waitFor(() =>
    expect(
      savedDrafts().map((saved) => ({
        cwd: saved.cwd,
        prompt: saved.fields.prompt,
        skillNames: saved.fields.skillNames,
      })),
    ).toEqual([
      {
        cwd: "/tmp/skill-occurrence-a",
        prompt: "/same and /same",
        skillNames: ["same"],
      },
    ]),
  );
});

test("returning to an earlier folder keeps its saved prompt when the shared prompt changed", async () => {
  const client = capableClient();
  await openForm(client);
  type("folder A saved prompt");

  await visitSpawnURL("/new?dir=/tmp/shared-prompt-other");
  type("shared prompt changed");

  await visitSpawnURL(`/new?dir=${CWD}`);
  expect(draft().fields.getState().prompt).toBe("shared prompt changed");
  expect(savedDrafts().map((saved) => saved.fields.prompt)).toContain("folder A saved prompt");
});

test("a timed-out start in another folder keeps its saved prompt", async () => {
  const answer = deferred<ThreadStartResponse>();
  const client = capableClient((fake) => fake.on("thread/start", () => answer.promise));
  window.history.pushState({}, "", "/new?dir=/tmp/timeout-saved-a");
  await openForm(client);
  type("timeout saved prompt");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));

  await visitSpawnURL("/new?dir=/tmp/timeout-saved-b");
  act(() => updateSpawnPrompt(draft(), ""));
  await act(async () => answer.reject(new RequestTimeoutError("no answer")));

  const saved = savedDrafts().find((record) => record.cwd === "/tmp/timeout-saved-a");
  expect(saved?.fields.prompt).toBe("timeout saved prompt");
  expect(saved?.pendingStart?.clientMutationId).toBe(starts(client)[0]?.clientMutationId);
});

test("starting a newer shared prompt keeps another folder's different saved prompt", async () => {
  const client = capableClient();
  window.history.pushState({}, "", "/new?dir=/tmp/kept-copy-a");
  await openForm(client);
  type("older folder prompt");

  await visitSpawnURL("/new?dir=/tmp/kept-copy-b");
  type("newer shared prompt");
  await pressStart();
  await waitFor(() => expect(savedDrafts().map((saved) => saved.fields.prompt)).toEqual(["older folder prompt"]));
});

test("starting one folder leaves another folder's unanswered start saved", async () => {
  const first = deferred<ThreadStartResponse>();
  const client = capableClient((fake) =>
    fake.on("thread/start", ({ cwd }) =>
      cwd === "/tmp/unanswered-copy-a" ? first.promise : startResponse("local:answered-b"),
    ),
  );
  window.history.pushState({}, "", "/new?dir=/tmp/unanswered-copy-a");
  await openForm(client);
  type("same shared prompt");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));

  await visitSpawnURL("/new?dir=/tmp/unanswered-copy-b");
  await pressStart();
  await waitFor(() => expect(savedDrafts().map((saved) => saved.cwd)).toEqual(["/tmp/unanswered-copy-a"]));
  expect(savedDrafts()[0]?.pendingStart?.clientMutationId).toBe(starts(client)[0]?.clientMutationId);
  await act(async () => first.resolve(startResponse("local:answered-a")));
  await waitFor(() => expect(savedDrafts()).toEqual([]));
});

test("an earlier folder's success keeps a still-waiting shared start saved", async () => {
  const first = deferred<ThreadStartResponse>();
  const second = deferred<ThreadStartResponse>();
  const client = capableClient((fake) =>
    fake.on("thread/start", ({ cwd }) => (cwd === "/tmp/earlier-success-a" ? first.promise : second.promise)),
  );
  window.history.pushState({}, "", "/new?dir=/tmp/earlier-success-a");
  await openForm(client);
  type("same shared prompt");
  await pastePicture();
  await waitFor(async () => expect(await storedBytes()).toBe(1));
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));

  await visitSpawnURL("/new?dir=/tmp/earlier-success-b");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(2));
  await act(async () => first.resolve(startResponse("local:answered-a")));

  await waitFor(() =>
    expect(savedDrafts().map((saved) => ({ cwd: saved.cwd, prompt: saved.fields.prompt }))).toEqual([
      { cwd: "/tmp/earlier-success-b", prompt: "same shared prompt[image 1]" },
    ]),
  );
  expect(savedDrafts()[0]?.pendingStart?.clientMutationId).toBe(starts(client)[1]?.clientMutationId);
  expect(draft().fields.getState().prompt).toBe("same shared prompt[image 1]");
  expect(await storedBytes()).toBe(1);

  await act(async () => second.resolve(startResponse("local:answered-b")));
  await waitFor(() => expect(savedDrafts()).toEqual([]));
  expect(draft().fields.getState().prompt).toBe("");
  await waitFor(async () => expect(await storedBytes()).toBe(0));
});

test("an earlier folder's success does not save another folder's newer prompt under the settled folder", async () => {
  const first = deferred<ThreadStartResponse>();
  const client = capableClient((fake) => fake.on("thread/start", () => first.promise));
  window.history.pushState({}, "", "/new?dir=/tmp/settled-copy-a");
  await openForm(client);
  type("prompt from a");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));

  await visitSpawnURL("/new?dir=/tmp/settled-copy-b");
  type("newer prompt in b");
  await act(async () => first.resolve(startResponse("local:answered-a")));

  await waitFor(() =>
    expect(
      savedDrafts()
        .map((saved) => `${saved.cwd}:${saved.fields.prompt}`)
        .sort(),
    ).toEqual(["/tmp/settled-copy-b:newer prompt in b"]),
  );
});

test("an earlier folder's success keeps a sibling unanswered start with the same image after its text edit", async () => {
  const first = deferred<ThreadStartResponse>();
  const second = deferred<ThreadStartResponse>();
  const client = capableClient((fake) =>
    fake.on("thread/start", ({ cwd }) => (cwd === "/tmp/edited-pending-a" ? first.promise : second.promise)),
  );
  window.history.pushState({}, "", "/new?dir=/tmp/edited-pending-a");
  await openForm(client);
  type("prompt a");
  await pastePicture();
  await waitFor(async () => expect(await storedBytes()).toBe(1));
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));

  await visitSpawnURL("/new?dir=/tmp/edited-pending-b");
  act(() => insertEditorTextAt(promptField(), 0, "edited "));
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(2));
  await act(async () => first.resolve(startResponse("local:edited-answered-a")));

  await waitFor(() =>
    expect(savedDrafts().map((saved) => ({ cwd: saved.cwd, prompt: saved.fields.prompt }))).toEqual([
      { cwd: "/tmp/edited-pending-b", prompt: "edited prompt a[image 1]" },
    ]),
  );
  expect(savedDrafts()[0]?.pendingStart?.clientMutationId).toBe(starts(client)[1]?.clientMutationId);
  expect(draft().fields.getState().prompt).toBe("edited prompt a[image 1]");
  expect(await storedBytes()).toBe(1);

  await act(async () => second.resolve(startResponse("local:edited-answered-b")));
  await waitFor(() => expect(savedDrafts()).toEqual([]));
  expect(draft().fields.getState().prompt).toBe("");
  await waitFor(async () => expect(await storedBytes()).toBe(0));
});

test("a pasted literal marker under an ACP harness stays prose across reload", async () => {
  const user = setupUser();
  const acp = { id: "review-agent", kind: "acp", label: "Reviewer" };
  const client = capableClient((fake) =>
    fake.on("evener/harnesses/list", () => ({
      data: [{ id: "evener", kind: "evener", label: "Evener" }, acp],
    })),
  );
  window.history.pushState({}, "", "/new?dir=/tmp/acp-literal-marker");
  await openForm(client);
  await user.click(screen.getByText("Advanced"));
  await user.selectOptions(screen.getByLabelText("Harness"), acp.id);
  act(() => pasteTextInto(promptField(), "[image 1]"));
  expect(draft().fields.getState().prompt).toBe("[image 1]");
  expect(draft().fields.getState().stagedImageRanges).toEqual([]);
  await waitFor(() => expect(savedDrafts()).toHaveLength(1));

  await reload(client);
  expect(screen.queryByTestId("spawn-unbacked-attachment")).toBeNull();
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
});

test("refused storage leaves the form working and startable", async () => {
  const client = capableClient();
  vi.spyOn(localStorage, "setItem").mockImplementation(() => {
    throw new DOMException("full", "QuotaExceededError");
  });
  await openForm(client);
  type("only in memory");
  expect(savedDrafts()).toEqual([]);
  await pressStart();
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));
  expect(JSON.stringify(starts(client)[0]?.input)).toContain("only in memory");
  vi.restoreAllMocks();
});

test("a picture storage refused comes back as a reference that holds Start until it is removed", async () => {
  const client = capableClient();
  await openForm(client);
  // @ts-expect-error a browser without IndexedDB
  globalThis.indexedDB = undefined;
  type("look at this");
  await pastePicture();
  await reload(client);
  const notice = await screen.findByTestId("spawn-unbacked-attachment");
  expect(screen.getByTestId<HTMLButtonElement>("spawn-submit").disabled).toBe(true);
  fireEvent.click(within(notice).getByRole("button"));
  await waitFor(() => expect(screen.queryByTestId("spawn-unbacked-attachment")).toBeNull());
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  expect(starts(client)[0]?.input?.map((item) => item.type)).toEqual(["text"]);
  expect(starts(client)[0]?.input?.[0]?.text?.trim()).toBe("look at this");
});

test("pictures storage cannot read yet stay on their tiles until it can", async () => {
  const client = capableClient();
  await openForm(client);
  type("patience");
  await pastePicture();
  await waitFor(async () => expect(await storedBytes()).toBe(1));
  const factory = globalThis.indexedDB;
  const broken = new IDBFactory();
  broken.open = () => {
    throw new Error("storage is busy");
  };
  globalThis.indexedDB = broken;
  await reload(client);
  expect(
    draft()
      .attachments.getState()
      .items.map((item) => item.pending),
  ).toEqual([true]);
  globalThis.indexedDB = factory;
  await waitFor(
    () =>
      expect(
        draft()
          .attachments.getState()
          .items.map((item) => item.pending),
      ).toEqual([false]),
    {
      timeout: 4000,
    },
  );
});

test("a picture over the limit is not taken into the saved form", async () => {
  const client = capableClient();
  await openForm(client);
  type("words stay");
  const { attachments } = draft();
  const picture = (marker: number, size: number) => ({
    stagedId: `picture-${marker}`,
    marker,
    kind: "image" as const,
    name: `${marker}.png`,
    mediaType: "image/png",
    size,
    blob: new Blob([new Uint8Array([marker])], { type: "image/png" }),
    pending: false,
  });
  act(() => attachments.setState({ items: [picture(1, 3), picture(2, 9 * 1024 * 1024)] }));
  expect(savedDrafts()[0]?.fields.prompt).toBe("words stay");
  expect(savedDrafts()[0]?.attachments.map((item) => item.marker)).toEqual([1]);
});

// Another tab is another page over the same storage. The page under test keeps
// its form in memory while the other one writes.
function otherTabWrites(change: (record: ReturnType<typeof savedDrafts>[number]) => string | null): void {
  const [record] = savedDrafts();
  if (!record) throw new Error("nothing is saved");
  const key = `evener.spawn.draft.v1.${record.id}`;
  const oldValue = localStorage.getItem(key);
  const newValue = change(structuredClone({ ...record, revision: "other-tab", editedAt: record.editedAt + 1 }));
  if (newValue === null) localStorage.removeItem(key);
  else localStorage.setItem(key, newValue);
  act(() => {
    window.dispatchEvent(new StorageEvent("storage", { key, oldValue, newValue }));
  });
}

test("two tabs that both edit keep both messages", async () => {
  const client = capableClient();
  await openForm(client);
  type("shared");
  otherTabWrites((record) => JSON.stringify({ ...record, fields: { ...record.fields, prompt: "from the other tab" } }));
  type("from this tab");
  expect(
    savedDrafts()
      .map((saved) => saved.fields.prompt)
      .sort(),
  ).toEqual(["from the other tab", "from this tab"]);
  await reload(client);
  expect(draft().fields.getState().prompt).toBe("from this tab");
  await pressStart();
  await waitFor(() => expect(savedDrafts().map((saved) => saved.fields.prompt)).toEqual(["from the other tab"]));
});

test("a tab keeps its message over a reload when another tab replaces it in the form", async () => {
  const client = capableClient();
  await openForm(client);
  type("from this tab");
  await pastePicture();
  const own = draft().fields.getState().prompt;
  otherTabWrites((record) =>
    JSON.stringify({ ...record, fields: { ...record.fields, prompt: "from the other tab" }, attachments: [] }),
  );
  await reload(client);
  expect(draft().fields.getState().prompt).toBe(own);
  await waitFor(async () => expect(await storedBytes()).toBe(1));
  expect(savedDrafts().map((saved) => saved.fields.prompt)).toContain("from the other tab");
});

test("a form another tab started is started under that tab's key and is not saved again", async () => {
  const first = capableClient((fake) => fake.on("thread/start", never));
  await openForm(first);
  type("one session");
  const untouched = JSON.stringify(savedDrafts()[0]);
  await pressStart();
  await waitFor(() => expect(starts(first)).toHaveLength(1));
  const started = JSON.stringify(savedDrafts()[0]);

  // This tab opened the form before the other one pressed Start.
  localStorage.setItem(`evener.spawn.draft.v1.${savedDrafts()[0]?.id}`, untouched);
  const second = capableClient();
  await reload(second);
  otherTabWrites(() => started);
  otherTabWrites(() => null);
  act(() => draft().fields.setState({ reasoningEffort: "" }));
  expect(savedDrafts()).toEqual([]);
  await pressStart();
  await waitFor(() => expect(starts(second)).toHaveLength(1));
  expect(starts(second)[0]?.clientMutationId).toBe(starts(first)[0]?.clientMutationId);
  await waitFor(() => expect(savedDrafts()).toEqual([]));
});

/** A second tab with its own memory, showing the form storage holds now. It
 * hears of this page's writes and removals when `hear` delivers them. */
async function openBesideThisPage() {
  const { setItem, removeItem } = localStorage;
  const listeners: ((event: StorageEvent) => void)[] = [];
  const listen = vi.spyOn(window, "addEventListener").mockImplementation((type, listener) => {
    if (type === "storage" && typeof listener === "function") listeners.push(listener as (event: StorageEvent) => void);
  });
  // The query makes it a module instance of its own.
  const secondTab = `./spawnDrafts?tab=${crypto.randomUUID()}`;
  const form: typeof import("./spawnDrafts") = await import(secondTab);
  listen.mockRestore();
  expect(listeners).toHaveLength(1);
  const shown = form.selectSpawnDirectory(CWD);
  await waitFor(() => expect(shown.attachments.getState().items.map((item) => item.pending)).toEqual([false]));

  let unheard: StorageEvent[] = [];
  let hearing = false;
  const note = (key: string, newValue: string | null) => {
    if (!hearing) unheard.push(new StorageEvent("storage", { key, oldValue: localStorage.getItem(key), newValue }));
  };
  const writes = vi.spyOn(localStorage, "setItem").mockImplementation((key, value) => {
    note(key, value);
    setItem.call(localStorage, key, value);
  });
  const removals = vi.spyOn(localStorage, "removeItem").mockImplementation((key) => {
    note(key, null);
    removeItem.call(localStorage, key);
  });
  onTestFinished(() => {
    writes.mockRestore();
    removals.mockRestore();
  });
  return {
    shown,
    hear() {
      const events = unheard;
      unheard = [];
      hearing = true;
      for (const event of events) for (const listener of listeners) listener(event);
      hearing = false;
    },
  };
}

test.each([
  { name: "as it was sent", hubTakesIds: true, changeModel: false },
  { name: "with another model chosen meanwhile", hubTakesIds: true, changeModel: true },
  { name: "on a hub that takes no start id", hubTakesIds: false, changeModel: false },
])("a started form with a picture is not saved again by another tab: $name", async ({ hubTakesIds, changeModel }) => {
  const answer = deferred<ThreadStartResponse>();
  const answering = (fake: FakeClient) => fake.on("thread/start", () => answer.promise);
  const client = hubTakesIds ? capableClient(answering) : readyClient(answering);
  await openForm(client);
  type("one session");
  await pastePicture();
  await waitFor(async () => expect(await storedBytes()).toBe(1));
  const other = await openBesideThisPage();
  expect(other.shown.fields.getState().prompt).toBe(draft().fields.getState().prompt);

  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  other.hear();
  if (changeModel) act(() => draft().fields.setState({ model: "openai/gpt-5" }));
  other.hear();
  await act(async () => answer.resolve(startResponse("local:one")));
  await waitFor(() => expect(draft().fields.getState().busy).toBe(false));
  other.hear();
  expect(savedDrafts()).toEqual([]);

  await openInNewTab(client, `/new?dir=${CWD}`);
  expect(draft().fields.getState().prompt).toBe("");
  expect(draft().attachments.getState().items).toEqual([]);
});

test("text and a picture added while Start is out are all that stays saved", async () => {
  const answer = deferred<ThreadStartResponse>();
  const client = capableClient((fake) => fake.on("thread/start", () => answer.promise));
  await openForm(client);
  type("sent words");
  await pastePicture();
  await waitFor(async () => expect(await storedBytes()).toBe(1));
  const other = await openBesideThisPage();
  const [sent] = savedDrafts()[0]?.attachments ?? [];

  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  other.hear();
  act(() => insertEditorTextAt(promptField(), 0, "typed since "));
  act(() => pastePngInto(promptField()));
  await waitFor(() =>
    expect(
      draft()
        .attachments.getState()
        .items.map((item) => item.pending),
    ).toEqual([false, false]),
  );
  const added = draft().attachments.getState().items[1]?.stagedId;
  other.hear();
  await act(async () => answer.resolve(startResponse("local:one")));
  await waitFor(() => expect(draft().fields.getState().busy).toBe(false));
  other.hear();

  expect(savedDrafts()).toHaveLength(1);
  const [kept] = savedDrafts();
  expect(kept?.fields.prompt).toContain("typed since ");
  expect(kept?.pendingStart).toBeNull();
  expect(kept?.attachments.map((item) => item.stagedId)).toEqual([added]);
  expect(added).not.toBe(sent?.stagedId);
  await waitFor(async () => expect(await storedBytes()).toBe(1));
});

test("signing this browser out keeps the form for the next sign-in", async () => {
  const user = setupUser();
  const client = capableClient();
  await openForm(client);
  type("after signing in again");
  cleanup();
  const here: SignInEntry = { id: "here", userAgent: "", createdAt: 1, lastUsedAt: 2, current: true };
  client.on("evener/signIn/list", () => ({ signIns: [here] }));
  client.on("evener/signIn/revoke", () => ({}));
  connectionStore.getState().connect(client);
  const reloadPage = vi.spyOn(pageReload, "reloadPage").mockImplementation(() => {});
  render(
    <ClientProvider client={client}>
      <SignInsCard />
    </ClientProvider>,
  );
  await waitFor(() => expect(document.querySelector('[data-sign-in="here"]')).not.toBeNull());
  await user.click(within(document.querySelector<HTMLElement>('[data-sign-in="here"]')!).getByRole("button"));
  await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Sign out" }));
  await waitFor(() => expect(reloadPage).toHaveBeenCalled());
  await reload(capableClient());
  expect(draft().fields.getState().prompt).toBe("after signing in again");
});

test("a machine that is away does not lose its place in the saved form", async () => {
  seedSources(HOSTS);
  const client = capableClient();
  await openForm(client);
  await chooseHost("buildbox");
  type("for the build machine");
  cleanup();
  seedSources(HOSTS.map((host) => (host.id === "buildbox" ? { ...host, online: false } : host)));
  await reload(client);
  expect(selectedHost()).not.toContain("buildbox");
  cleanup();
  seedSources(HOSTS);
  await reload(client);
  expect(selectedHost()).toContain("buildbox");
  expect(draft().fields.getState().prompt).toBe("for the build machine");
});

const REMOTE_DIR = "/srv/project";

async function seedBuildbox(state: "online" | "offline" | "removed"): Promise<void> {
  await act(async () =>
    seedSources(
      HOSTS.filter((host) => host.id !== "buildbox" || state !== "removed").map((host) =>
        host.id === "buildbox" && state === "offline"
          ? { ...host, online: false, threadStartIdempotency: false }
          : host,
      ),
    ),
  );
}

/** A client whose hub does not have REMOTE_DIR, and whose first start ends as
 * `firstStart` says. */
function buildboxClient(firstStart: () => Promise<ThreadStartResponse>, configure?: (fake: FakeClient) => void) {
  let presses = 0;
  return capableClient((fake) => {
    fake.on("evener/path/validate", ({ path }) => ({ path: "", valid: path !== REMOTE_DIR }));
    fake.on("thread/start", () => {
      presses += 1;
      return presses === 1 ? firstStart() : startResponse("buildbox:found");
    });
    configure?.(fake);
  });
}

async function startOnBuildbox(client: FakeClient, defaultModel?: string): Promise<void> {
  const user = setupUser();
  await seedBuildbox("online");
  await openForm(client);
  await chooseHost("buildbox");
  await setWorkingDir(user, REMOTE_DIR);
  type("run it once");
  if (defaultModel) await waitFor(() => expectResolvedDefaultModel(defaultModel));
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  expect(starts(client)[0]).toMatchObject({ source: "buildbox", cwd: REMOTE_DIR });
  expect(starts(client)[0]?.clientMutationId).toBeTruthy();
}

async function expectStartHeld(client: FakeClient): Promise<void> {
  const sent = starts(client).length;
  expect(screen.getByTestId<HTMLButtonElement>("spawn-submit").disabled).toBe(true);
  await act(async () => fireEvent.keyDown(promptField(), { key: "Enter", ctrlKey: true }));
  await settled();
  expect(starts(client)).toHaveLength(sent);
}

const timedOut = () => Promise.reject(new RequestTimeoutError("no answer"));

test("an unanswered start keeps its machine and folder while the machine is away, and repeats on its return", async () => {
  let resolves: () => Promise<unknown> = async () => ({
    effective: { model: "anthropic/claude-sonnet-4-5", modelFallbacks: ["openai/gpt-5"] },
    layers: {},
    provenance: {},
  });
  const client = buildboxClient(timedOut, (fake) =>
    fake.on("evener/host/request", (params) => {
      const { method } = params as HostRequestParams;
      return method === "evener/launch/resolve" ? resolves() : routedDiscoveryDefault(method);
    }),
  );
  await startOnBuildbox(client, "anthropic/claude-sonnet-4-5");
  expect(starts(client)[0]?.launchOverrides?.modelFallbacks).toEqual(["openai/gpt-5"]);

  await seedBuildbox("offline");
  expect(selectedHost()).toContain("buildbox");
  expectWorkingDir(REMOTE_DIR);
  await expectStartHeld(client);

  // The defaults the first request was filled in with have not loaded again.
  resolves = () => new Promise(() => {});
  await seedBuildbox("online");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(2));
  expect(starts(client)[1]).toEqual(starts(client)[0]);
});

test("a machine that leaves before the answer is lost keeps its start", async () => {
  const answer = deferred<ThreadStartResponse>();
  const client = buildboxClient(() => answer.promise);
  await startOnBuildbox(client);
  await seedBuildbox("offline");
  await act(async () => answer.reject(new RequestTimeoutError("no answer")));
  await expectStartHeld(client);
  await seedBuildbox("online");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(2));
  expect(starts(client)[1]).toEqual(starts(client)[0]);
});

test("a reopened form waits for the machine of its unanswered start", async () => {
  const dying = buildboxClient(never);
  await startOnBuildbox(dying);

  let away = true;
  const answered: string[] = [];
  const next = capableClient((fake) => {
    fake.on("evener/path/validate", ({ path }) => ({ path: "", valid: path !== REMOTE_DIR }));
    fake.on("evener/host/request", (params) => {
      if (away) throw new WireError("host unreachable", -32014, { evenerErrorInfo: "sessionUnavailable" });
      const { method } = params as HostRequestParams;
      answered.push(method);
      return routedDiscoveryDefault(method);
    });
  });
  cleanup();
  await seedBuildbox("offline");
  await reload(next);
  expect(selectedHost()).toContain("buildbox");
  expectWorkingDir(REMOTE_DIR);
  await expectStartHeld(next);

  away = false;
  await seedBuildbox("online");
  expect(answered).toEqual(expect.arrayContaining(["evener/harnesses/list", "evener/instance/list"]));
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(next)[0]).toEqual(starts(dying)[0]);
});

test("a reopened form reads its machine's harnesses again when the machine is back", async () => {
  const dying = buildboxClient(never);
  await seedBuildbox("online");
  await openForm(dying);
  await chooseHost("buildbox");
  act(() => draft().fields.setState({ harness: "external", harnessChosen: true }));
  type("run it once");
  await pressStart();
  await waitFor(() => expect(starts(dying)).toHaveLength(1));

  let away = true;
  const next = capableClient((fake) =>
    fake.on("evener/host/request", (params) => {
      if (away) throw new WireError("host unreachable", -32014, { evenerErrorInfo: "sessionUnavailable" });
      return routedDiscoveryDefault((params as HostRequestParams).method);
    }),
  );
  cleanup();
  await seedBuildbox("offline");
  await reload(next);
  await expectStartHeld(next);
  away = false;
  await seedBuildbox("online");
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(next)[0]).toEqual(starts(dying)[0]);
});

test.each(["offline", "removed"] as const)(
  "choosing another machine while the one of an unanswered start is %s is a new start",
  async (state) => {
    const client = buildboxClient(timedOut);
    await startOnBuildbox(client);
    await seedBuildbox(state);
    await expectStartHeld(client);
    await chooseHost("Local");
    await pressStart();
    await waitFor(() => expect(starts(client)).toHaveLength(2));
    const [first, second] = starts(client);
    expect(second?.source).toBeUndefined();
    expect(second?.clientMutationId).toBeTruthy();
    expect(second?.clientMutationId).not.toBe(first?.clientMutationId);
  },
);

test("choosing another folder after an unanswered start is a new start", async () => {
  const user = setupUser();
  const client = buildboxClient(timedOut);
  await startOnBuildbox(client);
  await seedBuildbox("offline");
  await seedBuildbox("online");
  await setWorkingDir(user, "/srv/other");
  type("run it once");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(2));
  const [first, second] = starts(client);
  expect(second).toMatchObject({ source: "buildbox", cwd: "/srv/other" });
  expect(second?.clientMutationId).toBeTruthy();
  expect(second?.clientMutationId).not.toBe(first?.clientMutationId);
});

test("a start the machine refused does not hold the form to that machine", async () => {
  const client = buildboxClient(() =>
    Promise.reject(new WireError("refused", -32000, { mutationOutcome: "notAccepted", retryDisposition: "none" })),
  );
  await startOnBuildbox(client);
  await seedBuildbox("offline");
  expect(selectedHost()).not.toContain("buildbox");
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(2));
  expect(starts(client)[1]?.source).toBeUndefined();
});

test("a link's text does not cost the message that was saved for its folder", async () => {
  const client = capableClient();
  await openForm(client);
  type("typed earlier");
  await openInNewTab(client, `/new?dir=${CWD}&prompt=linked`);
  expect(draft().fields.getState().prompt).toBe("linked");
  // The reload keeps an edit instead of taking the link's text again.
  type("linked and edited");
  await reload(client);
  expect(draft().fields.getState().prompt).toBe("linked and edited");
  await pressStart();
  await waitFor(() => expect(savedDrafts().map((saved) => saved.fields.prompt)).toEqual(["typed earlier"]));
});

test("a record this page cannot read is left alone and opens no form", () => {
  localStorage.setItem("evener.spawn.draft.v1.unreadable", JSON.stringify({ version: 2, id: "unreadable" }));
  expect(selectSpawnDirectory(CWD).fields.getState().prompt).toBe("");
  expect(localStorage.getItem("evener.spawn.draft.v1.unreadable")).not.toBeNull();
});

const ENV_SECRET = "E2E_ENV_VALUE_7f3a";
const SERVER_SECRET = "E2E_SERVER_ARG_91bc";
const LAUNCH_OPTIONS = [
  { field: "max_rounds", wireField: "maxRounds", label: "Max rounds", kind: "integer", group: "g", perLaunch: true },
  { field: "mcps", wireField: "mcps", label: "MCP servers", kind: "mcpServerList", group: "g", perLaunch: true },
  { field: "env", wireField: "env", label: "Environment", kind: "envMap", group: "g", perLaunch: true },
];

function advancedClient(configure?: (fake: FakeClient) => void): FakeClient {
  return capableClient((fake) => {
    fake.on("evener/launch/schema", () => ({ options: LAUNCH_OPTIONS }));
    configure?.(fake);
  });
}

/** Adds one entry to an advanced launch setting that holds a list. */
async function enterLaunchSetting(wireField: "env" | "mcps", entry: string): Promise<void> {
  if (!document.querySelector("[data-launch-field]")) fireEvent.click(screen.getByTestId("spawn-advanced-summary"));
  const row = await waitFor(() => {
    const found = document.querySelector<HTMLElement>(`[data-launch-field="${wireField}"]`);
    if (!found) throw new Error(`${wireField} is not offered yet`);
    return found;
  });
  const input = within(row).getByRole("textbox", { hidden: true });
  fireEvent.change(input, { target: { value: entry } });
  const form = input.closest("form");
  if (!form) throw new Error("the add field has no form");
  await act(async () => fireEvent.submit(form));
}

async function enterBoth(env = `TOKEN=${ENV_SECRET}`, server = `docs=run --key ${SERVER_SECRET}`): Promise<void> {
  await enterLaunchSetting("env", env);
  await enterLaunchSetting("mcps", server);
}

/** Everything the browser keeps, whichever store holds it. */
async function rawStorage(): Promise<string> {
  const kept: unknown[] = [];
  for (const storage of [localStorage, sessionStorage])
    for (let index = 0; index < storage.length; index += 1) {
      const key = storage.key(index) ?? "";
      kept.push(key, storage.getItem(key));
    }
  for (const { name, version } of await indexedDB.databases()) {
    const database = await requestResult(indexedDB.open(name ?? "", version));
    for (const store of database.objectStoreNames) {
      const rows = database.transaction(store, "readonly").objectStore(store);
      const [keys, values] = await Promise.all([requestResult(rows.getAllKeys()), requestResult(rows.getAll())]);
      kept.push(store, keys, await Promise.all(values.map((value) => (value instanceof Blob ? value.text() : value))));
    }
    database.close();
  }
  return JSON.stringify(kept);
}

async function expectNothingSecretKept(): Promise<void> {
  const raw = await rawStorage();
  // The scan sees the saved form at all.
  expect(raw).toContain("evener.spawn.draft.v1.");
  expect(raw).not.toContain(ENV_SECRET);
  expect(raw).not.toContain(SERVER_SECRET);
}

const notKeptNotice = () => screen.queryByTestId("spawn-settings-not-kept");

/** A form with both settings whose Start got no answer before the page ended. */
async function startUnanswered(prompt: string): Promise<ThreadStartParams> {
  const dying = advancedClient((fake) => fake.on("thread/start", never));
  await openForm(dying);
  if (prompt !== "") type(prompt);
  await enterBoth();
  await pressStart();
  await waitFor(() => expect(starts(dying)).toHaveLength(1));
  const [params] = starts(dying);
  if (!params) throw new Error("no start left the page");
  expect(params.launchOverrides).toMatchObject({
    env: { TOKEN: ENV_SECRET },
    mcps: [{ name: "docs", command: "run", args: ["--key", SERVER_SECRET] }],
  });
  return params;
}

test("environment values and inline servers never reach browser storage", async () => {
  const written = vi.spyOn(Object.getPrototypeOf(localStorage), "setItem");
  const answer = deferred<ThreadStartResponse>();
  const client = advancedClient((fake) => fake.on("thread/start", () => answer.promise));
  await openForm(client);
  type("needs a token");
  await enterBoth();
  expect(notKeptNotice()).toBeNull();
  await pastePicture();
  await waitFor(async () => expect(await storedBytes()).toBe(1));
  await expectNothingSecretKept();

  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  await expectNothingSecretKept();

  const next = advancedClient();
  await reload(next);
  await expectNothingSecretKept();
  await enterBoth();
  await expectNothingSecretKept();
  await pressStart();
  await waitFor(() => expect(savedDrafts()).toEqual([]));
  const raw = await rawStorage();
  expect(raw + JSON.stringify(written.mock.calls)).not.toContain(ENV_SECRET);
  expect(raw + JSON.stringify(written.mock.calls)).not.toContain(SERVER_SECRET);
  written.mockRestore();
});

test.each(["with these words", ""])(
  "the same settings entered again go out under the old id (text: %j)",
  async (prompt) => {
    const first = await startUnanswered(prompt);
    const next = advancedClient();
    await reload(next);
    expect(starts(next)).toHaveLength(0);
    expect(notKeptNotice()).not.toBeNull();
    await enterBoth();
    await pressStart();
    await waitFor(() => expect(starts(next)).toHaveLength(1));
    // The hub refuses a key that comes back with another request.
    expect(starts(next)[0]).toEqual(first);
    await waitFor(() => expect(savedDrafts()).toEqual([]));
  },
);

test("the order environment variables are entered in does not make another form", async () => {
  const dying = advancedClient((fake) => fake.on("thread/start", never));
  await openForm(dying);
  type("two variables");
  await enterLaunchSetting("env", "ZED=1");
  await enterLaunchSetting("env", "ABLE=2");
  await pressStart();
  await waitFor(() => expect(starts(dying)).toHaveLength(1));
  const next = advancedClient();
  await reload(next);
  await enterLaunchSetting("env", "ABLE=2");
  await enterLaunchSetting("env", "ZED=1");
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(next)[0]).toEqual(starts(dying)[0]);
});

test.each([
  ["another environment value", async () => enterBoth("TOKEN=other")],
  ["another server", async () => enterBoth(undefined, "docs=run --key other")],
  ["only the environment", async () => enterLaunchSetting("env", `TOKEN=${ENV_SECRET}`)],
  ["nothing", async () => {}],
])("a reopened form with %s starts under a new id", async (_name, enter) => {
  const first = await startUnanswered("changed settings");
  const next = advancedClient();
  await reload(next);
  await enter();
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(next)[0]?.clientMutationId).toBeTruthy();
  expect(starts(next)[0]?.clientMutationId).not.toBe(first.clientMutationId);
});

test("the notice about settings that were not kept goes when one is entered", async () => {
  const client = advancedClient();
  await openForm(client);
  type("come back to this");
  await enterLaunchSetting("env", `TOKEN=${ENV_SECRET}`);
  await reload(client);
  expect(notKeptNotice()).not.toBeNull();
  // Any other edit leaves it, also across another reload.
  type("come back to this, edited");
  expect(notKeptNotice()).not.toBeNull();
  await reload(client);
  expect(notKeptNotice()).not.toBeNull();
  await enterLaunchSetting("env", "TOKEN=again");
  expect(notKeptNotice()).toBeNull();
});

test("a dismissed notice about settings that were not kept stays away", async () => {
  const client = advancedClient();
  await openForm(client);
  type("no longer needs them");
  await enterBoth();
  await reload(client);
  await act(async () => fireEvent.click(screen.getByTestId("spawn-settings-not-kept-dismiss")));
  expect(notKeptNotice()).toBeNull();
  await reload(client);
  expect(notKeptNotice()).toBeNull();
  expect(draft().fields.getState().prompt).toBe("no longer needs them");
});

test("a form without such settings reopens without the notice", async () => {
  const client = advancedClient();
  await openForm(client);
  type("ordinary");
  await reload(client);
  expect(notKeptNotice()).toBeNull();
});

test("an unanswered empty form keeps its id while its settings are still missing", async () => {
  const first = await startUnanswered("");
  const next = advancedClient();
  await reload(next);
  act(() => draft().fields.setState({ reasoningEffort: "high" }));
  act(() => draft().fields.setState({ reasoningEffort: "" }));
  await reload(next);
  await enterBoth();
  await pressStart();
  await waitFor(() => expect(starts(next)).toHaveLength(1));
  expect(starts(next)[0]).toEqual(first);
});

test("a start also removes another record of the same form with settings left out", async () => {
  await startUnanswered("two records");
  const [record] = savedDrafts();
  localStorage.setItem("evener.spawn.draft.v1.twin", JSON.stringify({ ...record, id: "twin", editedAt: 1 }));
  const next = advancedClient();
  await reload(next);
  await enterBoth();
  await pressStart();
  await waitFor(() => expect(savedDrafts()).toEqual([]));
});

test("a reopened tab takes the id another tab started the same form under", async () => {
  await openForm(advancedClient());
  type("in two tabs");
  await enterBoth();
  const [untouched] = savedDrafts();
  const starting = advancedClient((fake) => fake.on("thread/start", never));
  await reload(starting);
  await enterBoth();
  await pressStart();
  await waitFor(() => expect(starts(starting)).toHaveLength(1));
  const key = `evener.spawn.draft.v1.${untouched?.id}`;
  const started = localStorage.getItem(key);
  // This page is the tab that reopened the form before the other one started it.
  localStorage.setItem(key, JSON.stringify(untouched));
  const client = advancedClient();
  await reload(client);
  localStorage.setItem(key, started ?? "");
  act(() => {
    window.dispatchEvent(new StorageEvent("storage", { key, newValue: started }));
  });
  await enterBoth();
  await pressStart();
  await waitFor(() => expect(starts(client)).toHaveLength(1));
  expect(starts(client)[0]).toEqual(starts(starting)[0]);
});
