import "fake-indexeddb/auto";
import "../session/testing/editorGeometry";
import type { SignInEntry, ThreadStartParams, ThreadStartResponse } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { beforeEach, expect, test, vi } from "vitest";
import { ClientProvider } from "../../shell/clientContext";
import * as pageReload from "../../shell/pageReload";
import { connectionStore } from "../../stores/connection";
import { resetNavigationStoreForTests } from "../../stores/navigation/store";
import { replaceEditorText } from "../session/testing/editor";
import { SignInsCard } from "../settings/sections/signIns";
import { readAttachmentBytes, savedDrafts } from "./spawnDraftStorage";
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
  pickModel,
  promptField,
  readyClient,
  renderSpawn,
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
  await waitFor(() => expectResolvedDefaultModel("claude-sonnet-4-5"));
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
