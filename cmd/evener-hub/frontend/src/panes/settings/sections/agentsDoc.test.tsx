import type { AgentsDocResponse, AnyNotification } from "@evener/appwire-client";
import { friendlyErrorMessage, WireError } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test } from "vitest";
import {
  agentsDocStore,
  agentsDocStoreForHost,
  resetAgentsDocHostInstancesForTests,
  resetAgentsDocStoreForTests,
} from "../../../stores/agentsDoc";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { Toast } from "../../../widgets";
import { getToasts, resetToastStoreForTests } from "../../../widgets/toast/store";
import { AgentsDocSection } from "./agentsDoc";
import { expectForwardedHost } from "./hostScopeTestUtils";

const DOC: AgentsDocResponse = { path: "/home/u/.config/evener/AGENTS.md", exists: true, content: "# hi\n" };
const BETA_DOC: AgentsDocResponse = { path: "/home/b/.config/evener/AGENTS.md", exists: true, content: "# beta\n" };

function connectFakeClient(doc: AgentsDocResponse = DOC): FakeClient {
  const fake = new FakeClient("ready");
  fake.on("evener/settings/agentsDoc/get", () => doc);
  fake.on("evener/settings/agentsDoc/set", (params) => ({ ...doc, exists: true, content: params.content }));
  connectionStore.getState().connect(fake);
  return fake;
}

// A WireError, as the hub really sends: friendlyErrorMessage passes a wire
// message through but replaces a plain Error with a generic line
// (mcp.test.tsx pins that), so a plain Error here would never reach the DOM.
function failingSaveClient(): FakeClient {
  const fake = connectFakeClient();
  fake.on("evener/settings/agentsDoc/set", () => {
    throw new WireError("read-only file system", -1);
  });
  return fake;
}

function renderSection() {
  return render(
    <>
      <Toast />
      <AgentsDocSection sectionId="agents-md" />
    </>,
  );
}

function editor(): HTMLTextAreaElement {
  return screen.getByRole("textbox", { name: "AGENTS.md contents" }) as HTMLTextAreaElement;
}

function saveButton(): HTMLButtonElement {
  return screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetAgentsDocStoreForTests();
  resetAgentsDocHostInstancesForTests();
  resetToastStoreForTests();
});

afterEach(() => {
  cleanup();
  resetAgentsDocHostInstancesForTests();
});

test("loads the file on mount and shows its path and content", async () => {
  connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  expect(screen.getByText("/home/u/.config/evener/AGENTS.md")).toBeTruthy();
});

test("a missing file renders an empty editor, not an error", async () => {
  connectFakeClient({ path: "/home/u/.config/evener/AGENTS.md", exists: false, content: "" });
  renderSection();
  await waitFor(() => expect(editor().value).toBe(""));
  expect(screen.queryByRole("alert")).toBeNull();
});

// The hub's own text is the whole point for a file editor - "permission
// denied" and "is a directory" are what tell the user what to fix - and it
// has to be announced, not just drawn. The store translates the failure while
// it still has its type, so a hub's WireError keeps its explanation and a
// client-side failure shows its friendly form, never the client's own text.
test.each([
  ["a hub-reported WireError", new WireError("permission denied", -32000)],
  ["a client-side failure", new Error("AppwireClient internal detail")],
])("a failed load from %s shows that error's friendly form and announces it", async (_name, err) => {
  const fake = new FakeClient("ready");
  fake.on("evener/settings/agentsDoc/get", () => {
    throw err;
  });
  connectionStore.getState().connect(fake);
  renderSection();
  await waitFor(() => expect(screen.getByRole("status").textContent).toContain(friendlyErrorMessage(err)));
  expect(screen.queryByText(/AppwireClient internal detail/)).toBeNull();
});

test("Save and Revert are disabled until the draft differs from the loaded file", async () => {
  connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  expect(saveButton().disabled).toBe(true);
  expect((screen.getByRole("button", { name: "Revert" }) as HTMLButtonElement).disabled).toBe(true);

  const user = userEvent.setup();
  await user.type(editor(), "more");
  expect(saveButton().disabled).toBe(false);
  expect((screen.getByRole("button", { name: "Revert" }) as HTMLButtonElement).disabled).toBe(false);
});

test("Revert restores the loaded content", async () => {
  connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");
  await user.click(screen.getByRole("button", { name: "Revert" }));
  expect(editor().value).toBe("# hi\n");
  expect(saveButton().disabled).toBe(true);
});

test("Save sends the draft, toasts, and the editor is clean afterwards", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");
  await user.click(saveButton());
  await waitFor(() => expect(getToasts().some((t) => t.text === "Saved AGENTS.md")).toBe(true));
  const set = fake.calls.find((c) => c.method === "evener/settings/agentsDoc/set");
  expect(set?.params).toEqual({ content: "# hi\nmore" });
  expect(saveButton().disabled).toBe(true);
  expect(editor().value).toBe("# hi\nmore");
});

test("a failed save shows the hub's error inline and keeps the draft", async () => {
  failingSaveClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");
  await user.click(saveButton());
  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("read-only file system"));
  expect(editor().value).toBe("# hi\nmore");
  expect(saveButton().disabled).toBe(false);
});

test("Revert clears a failed save's error", async () => {
  failingSaveClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");
  await user.click(saveButton());
  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("read-only file system"));

  await user.click(screen.getByRole("button", { name: "Revert" }));
  expect(screen.queryByRole("alert")).toBeNull();
});

test("Load current clears a failed save's error", async () => {
  const fake = failingSaveClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");
  await user.click(saveButton());
  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("read-only file system"));

  act(() => {
    fake.emitNotification({
      method: "evener/settings/agentsDoc/changed",
      params: { ...DOC, content: "# from the TUI\n" },
    } as AnyNotification);
  });
  await user.click(screen.getByRole("button", { name: "Load current" }));
  expect(screen.queryByRole("alert")).toBeNull();
});

test("a changed broadcast while the draft is clean replaces the editor", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  act(() => {
    fake.emitNotification({
      method: "evener/settings/agentsDoc/changed",
      params: { ...DOC, content: "# from the TUI\n" },
    } as AnyNotification);
  });
  await waitFor(() => expect(editor().value).toBe("# from the TUI\n"));
  expect(screen.queryByRole("status")).toBeNull();
});

test("a changed broadcast while the draft is dirty keeps the draft and offers Load current", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");
  act(() => {
    fake.emitNotification({
      method: "evener/settings/agentsDoc/changed",
      params: { ...DOC, content: "# from the TUI\n" },
    } as AnyNotification);
  });
  await waitFor(() => expect(screen.getByRole("status")).toBeTruthy());
  expect(editor().value).toBe("# hi\nmore");

  await user.click(screen.getByRole("button", { name: "Load current" }));
  expect(editor().value).toBe("# from the TUI\n");
  expect(screen.queryByRole("status")).toBeNull();
  expect(saveButton().disabled).toBe(true);
});

// The hub broadcasts every write, this client's own save included, and
// Task 4's store deliberately does not suppress that self-echo: the section's
// content-keyed stale test is what makes the echo inert. An echo arriving
// after the user has typed again is where a dirtiness-keyed test would go
// wrong, so that is the shape this pins.
test("a changed broadcast echoing this client's own save leaves later keystrokes alone", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");
  await user.click(saveButton());
  // The whole round-trip has settled: the toast landed and the editor is
  // editable again (it is disabled only while saving).
  await waitFor(() => {
    expect(getToasts().some((t) => t.text === "Saved AGENTS.md")).toBe(true);
    expect(editor().disabled).toBe(false);
  });
  await user.type(editor(), " again");

  act(() => {
    fake.emitNotification({
      method: "evener/settings/agentsDoc/changed",
      params: { ...DOC, content: "# hi\nmore" },
    } as AnyNotification);
  });

  expect(editor().value).toBe("# hi\nmore again");
  expect(screen.queryByRole("status")).toBeNull();
});

// The hub takes last write wins, so a save a broadcast superseded did land -
// and someone else's write went over it a moment later. The store resolves
// such a save with that newer document, which is the section's only sign that
// what it just wrote is already gone.
test("a save superseded by a broadcast keeps the changed-on-disk note", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");

  let finishWriting!: (doc: AgentsDocResponse) => void;
  fake.on(
    "evener/settings/agentsDoc/set",
    () =>
      new Promise<AgentsDocResponse>((resolve) => {
        finishWriting = resolve;
      }),
  );
  await user.click(saveButton());

  act(() => {
    fake.emitNotification({
      method: "evener/settings/agentsDoc/changed",
      params: { ...DOC, content: "# theirs\n" },
    } as AnyNotification);
  });
  await act(async () => {
    finishWriting({ ...DOC, content: "# hi\nmore" });
  });

  await waitFor(() =>
    expect(getToasts().some((t) => t.kind === "warning" && t.text.startsWith("Saved AGENTS.md, but"))).toBe(true),
  );
  expect(getToasts().some((t) => t.text === "Saved AGENTS.md")).toBe(false);
  expect(screen.getByRole("status")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Load current" })).toBeTruthy();
  expect(editor().value).toBe("# hi\nmore");
});

// The read that superseded the save then lands - holding exactly what the
// editor has, because the save it fenced out is what put it there. The file
// on disk IS the draft, so there is nothing to warn about and nothing to save.
test("a read landing after a superseded save re-syncs a draft that matches disk", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");

  let finishWriting!: (doc: AgentsDocResponse) => void;
  fake.on(
    "evener/settings/agentsDoc/set",
    () =>
      new Promise<AgentsDocResponse>((resolve) => {
        finishWriting = resolve;
      }),
  );
  await user.click(saveButton());

  // A read started behind the write fences it out: the store resolves the
  // save with the document it still holds, which is the pre-save file.
  let finishReading!: (doc: AgentsDocResponse) => void;
  fake.on(
    "evener/settings/agentsDoc/get",
    () =>
      new Promise<AgentsDocResponse>((resolve) => {
        finishReading = resolve;
      }),
  );
  act(() => {
    void agentsDocStore.getState().fetch();
  });

  const sent: AgentsDocResponse = { ...DOC, content: "# hi\nmore" };
  await act(async () => {
    finishWriting(sent);
  });
  await waitFor(() => expect(screen.getByRole("status")).toBeTruthy());
  expect(saveButton().disabled).toBe(false);

  await act(async () => {
    finishReading(sent);
  });
  await waitFor(() => expect(screen.queryByRole("status")).toBeNull());
  expect(saveButton().disabled).toBe(true);
  expect(editor().value).toBe("# hi\nmore");
});

// A save whose client was replaced mid-flight resolves with its own raw
// response, because the store refuses to land anything for a socket that is
// gone - and the replacement's reconnect refetch may already have put a newer
// document there. So the resolved value is not evidence about the file any
// more; the document the store holds is, and that is what the save is judged
// against.
test("a save resolving on a replaced client defers to the document the replacement fetched", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");

  let finishWriting!: (doc: AgentsDocResponse) => void;
  fake.on(
    "evener/settings/agentsDoc/set",
    () =>
      new Promise<AgentsDocResponse>((resolve) => {
        finishWriting = resolve;
      }),
  );
  await user.click(saveButton());

  // A fresh client - a banner retry - whose reconnect refetch lands first.
  act(() => {
    connectFakeClient({ ...DOC, content: "# theirs\n" });
  });
  await waitFor(() => expect(screen.getByRole("status")).toBeTruthy());

  await act(async () => {
    finishWriting({ ...DOC, content: "# hi\nmore" });
  });

  await waitFor(() =>
    expect(getToasts().some((t) => t.kind === "warning" && t.text.startsWith("Saved AGENTS.md, but"))).toBe(true),
  );
  expect(getToasts().some((t) => t.text === "Saved AGENTS.md")).toBe(false);
  expect(screen.getByRole("status")).toBeTruthy();
  expect(editor().value).toBe("# hi\nmore");
});

// An automatic reconnect keeps the same client - only a banner retry brings
// a fresh one - and the editor heard no `changed` broadcast while the socket
// was down. A one-shot mount fetch would leave it holding pre-drop content,
// and the next Save would push that over whatever the reconnected hub has.
test("a reconnect refetches the file", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));

  act(() => {
    fake.on("evener/settings/agentsDoc/get", () => ({ ...DOC, content: "# while we were away\n" }));
    fake.emitStateChange("reconnecting");
    fake.emitReady();
  });
  await waitFor(() => expect(editor().value).toBe("# while we were away\n"));
});

// A refetch that fails leaves `doc` where it was, so the editor goes on
// showing a copy it can no longer confirm - and a Save from there would push
// that over whatever is on disk now. Save stays enabled anyway: a reload that
// failed because the hub is unreachable fails a save the same way, and
// disabling it would only trap the draft. When that save lands, the notice
// has to go with it - the editor is no longer showing an unconfirmed copy.
test("a failed reload after a successful load shows a reload notice and keeps the editor", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));

  act(() => {
    fake.on("evener/settings/agentsDoc/get", () => {
      throw new WireError("reload-failure-from-hub", -1);
    });
    fake.emitStateChange("reconnecting");
    fake.emitReady();
  });

  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("reload-failure-from-hub"));
  expect(editor().value).toBe("# hi\n");

  const user = userEvent.setup();
  await user.type(editor(), "more");
  expect(saveButton().disabled).toBe(false);

  await user.click(saveButton());
  await waitFor(() => expect(getToasts().some((t) => t.text === "Saved AGENTS.md")).toBe(true));
  expect(screen.queryByRole("alert")).toBeNull();
});

// The notice is the only sign the copy on screen is unconfirmed, so it carries
// the way out of that state: a reload that failed because the hub blinked
// succeeds on the next try, and the user should not have to reach a refetch
// through a reconnect to get one.
test("Reload in the reload notice re-reads the file", async () => {
  const fake = connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));

  act(() => {
    fake.on("evener/settings/agentsDoc/get", () => {
      throw new WireError("reload-failure-from-hub", -1);
    });
    fake.emitStateChange("reconnecting");
    fake.emitReady();
  });
  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("reload-failure-from-hub"));

  fake.on("evener/settings/agentsDoc/get", () => ({ ...DOC, content: "# back\n" }));
  await userEvent.setup().click(screen.getByRole("button", { name: "Reload" }));
  await waitFor(() => expect(editor().value).toBe("# back\n"));
  expect(screen.queryByRole("alert")).toBeNull();
});

test("a reconnect while the draft is dirty keeps the draft and offers Load current", async () => {
  connectFakeClient();
  renderSection();
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  const user = userEvent.setup();
  await user.type(editor(), "more");

  act(() => {
    connectFakeClient({ ...DOC, content: "# while we were away\n" });
  });
  await waitFor(() => expect(screen.getByRole("status")).toBeTruthy());
  expect(editor().value).toBe("# hi\nmore");

  await user.click(screen.getByRole("button", { name: "Load current" }));
  expect(editor().value).toBe("# while we were away\n");
});

// The section's own host contract, pinned without the shared frame: a
// host-scoped parent hands it a different `host` - and therefore a different
// store, whose document may already be cached - without unmounting it. The
// editor's reset has to be atomic with that swap, because the document-sync
// effect runs in the same commit and reads the draft and baseline this render
// closes over; a draft and baseline left over from the host the user left are
// read as "this document changed on disk" and blank the editor.
test("a host switch shows the new host's cached document, never the previous host's draft", async () => {
  const fake = connectFakeClient();
  fake.on("evener/host/request", (params) => {
    const forwarded = params as { host: string; method: string };
    if (forwarded.method === "evener/settings/agentsDoc/get") return BETA_DOC as never;
    throw new Error(`unexpected forwarded method ${forwarded.method}`);
  });
  // Beta's own file is already cached: an earlier visit to that host read it.
  await agentsDocStoreForHost("beta").getState().fetch();

  const { rerender } = render(
    <>
      <Toast />
      <AgentsDocSection sectionId="agents-md" host="local" />
    </>,
  );
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  fireEvent.change(editor(), { target: { value: "# draft for this hub\n" } });
  expect(editor().value).toBe("# draft for this hub\n");

  rerender(
    <>
      <Toast />
      <AgentsDocSection sectionId="agents-md" host="beta" />
    </>,
  );

  await waitFor(() => expect(editor().value).toBe("# beta\n"));
  expectForwardedHost(fake, "beta");
  expect(screen.queryByRole("status")).toBeNull();
  // The new host's document IS the baseline, so there is nothing to save.
  expect(saveButton().disabled).toBe(true);
});

// The sharper half of the same race, pinned deterministically (rerender is
// act-wrapped, so the commit order is the real one): the new host's cached
// document happens to equal what this hub's draft holds. The stale sync then
// adopts THAT as the baseline while the reset empties the draft, arming Save
// over an EMPTY body - which would write this hub's file-as-empty to the host
// just switched to. Asserted before the value on purpose: a value assertion
// would fail first and hide the hazard.
test("a host switch whose document equals the old draft never arms Save over an empty body", async () => {
  const fake = connectFakeClient();
  fake.on("evener/host/request", (params) => {
    const forwarded = params as { host: string; method: string };
    if (forwarded.method === "evener/settings/agentsDoc/get") return BETA_DOC as never;
    throw new Error(`unexpected forwarded method ${forwarded.method}`);
  });
  await agentsDocStoreForHost("beta").getState().fetch();

  const { rerender } = render(
    <>
      <Toast />
      <AgentsDocSection sectionId="agents-md" host="local" />
    </>,
  );
  await waitFor(() => expect(editor().value).toBe("# hi\n"));
  // The draft equals the document beta's store already holds.
  fireEvent.change(editor(), { target: { value: "# beta\n" } });
  expect(editor().value).toBe("# beta\n");

  rerender(
    <>
      <Toast />
      <AgentsDocSection sectionId="agents-md" host="beta" />
    </>,
  );

  await waitFor(() => expect(saveButton().disabled).toBe(true));
  expectForwardedHost(fake, "beta");
  expect(editor().value).toBe("# beta\n");
  expect(screen.queryByRole("status")).toBeNull();
});

test("reopening the editor restores a local draft and keeps a changed baseline visible", async () => {
  const client = connectFakeClient();
  const first = renderSection();
  await screen.findByDisplayValue(DOC.content.trim());
  fireEvent.change(editor(), { target: { value: "edited instructions" } });
  first.unmount();
  client.on("evener/settings/agentsDoc/get", () => ({ ...DOC, content: "changed on host" }));
  renderSection();
  await waitFor(() => expect(agentsDocStore.getState().doc?.content).toBe("changed on host"));
  expect(editor().value).toBe("edited instructions");
  expect(client.calls.some((call) => call.method === "evener/settings/agentsDoc/set")).toBe(false);
});
