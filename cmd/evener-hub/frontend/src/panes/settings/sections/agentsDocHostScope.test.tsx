import type { AgentsDocResponse } from "@evener/appwire-client";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test } from "vitest";
import {
  agentsDocStoreForHost,
  resetAgentsDocHostInstancesForTests,
  resetAgentsDocStoreForTests,
} from "../../../stores/agentsDoc";
import { setSettingsHost } from "../../../stores/settingsHost";
import { Toast } from "../../../widgets";
import { AgentsDocHostScope } from "./agentsDoc";
import {
  cleanupHostScopeForTests,
  connectWithBeta,
  expectForwardedHost,
  hasForwardedMethod,
  resetHostScopeForTests,
} from "./hostScopeTestUtils";

// The AGENTS.md settings surface's host scope (component 07b): a remote
// selection shows AND changes that host's own file through evener/host/request,
// never this hub's. Local stays the plain-call section.

const BETA_DOC: AgentsDocResponse = { path: "/home/b/.config/evener/AGENTS.md", exists: true, content: "# beta\n" };
const CONTROLLER_DOC: AgentsDocResponse = {
  path: "/home/c/.config/evener/AGENTS.md",
  exists: true,
  content: "# controller\n",
};

function editor(): HTMLTextAreaElement {
  return screen.getByRole("textbox", { name: "AGENTS.md contents" }) as HTMLTextAreaElement;
}

const resetAgentsDocStores = () => {
  resetAgentsDocStoreForTests();
  resetAgentsDocHostInstancesForTests();
};

beforeEach(() => {
  resetHostScopeForTests("/settings/agents-md", resetAgentsDocStores);
});

afterEach(() => {
  cleanupHostScopeForTests(resetAgentsDocHostInstancesForTests);
});

test("with this hub selected the section issues the plain agentsDoc calls and never the proxy", async () => {
  const fake = connectWithBeta({
    local: {
      "evener/settings/agentsDoc/get": () => CONTROLLER_DOC,
    },
    beta: {},
  });
  fake.on("evener/host/request", () => {
    throw new Error("the local hub must never route through the proxy");
  });

  render(
    <>
      <Toast />
      <AgentsDocHostScope sectionId="agents-md" />
    </>,
  );

  await waitFor(() => expect(editor().value).toBe("# controller\n"));
  expect(fake.calls.some((call) => call.method === "evener/host/request")).toBe(false);
});

test("a remote selection shows AND changes that host's own file, never this hub's", async () => {
  const fake = connectWithBeta({
    local: {
      "evener/settings/agentsDoc/get": () => {
        throw new Error("a remote selection must not read this hub's AGENTS.md");
      },
      "evener/settings/agentsDoc/set": () => {
        throw new Error("a remote selection must not write this hub's AGENTS.md");
      },
    },
    beta: {
      "evener/settings/agentsDoc/get": () => BETA_DOC,
      "evener/settings/agentsDoc/set": (params) => ({
        ...BETA_DOC,
        content: (params as { content?: string }).content,
      }),
    },
  });

  setSettingsHost("beta");
  render(
    <>
      <Toast />
      <AgentsDocHostScope sectionId="agents-md" />
    </>,
  );

  await waitFor(() => expect(editor().value).toBe("# beta\n"));

  const user = userEvent.setup();
  await user.clear(editor());
  await user.type(editor(), "# beta edited\n");
  await user.click(screen.getByRole("button", { name: "Save" }));

  await waitFor(() => expect(hasForwardedMethod(fake, "evener/settings/agentsDoc/set")).toBe(true));
  expectForwardedHost(fake, "beta");
  // Every call reached the proxy; none named the controller's own methods.
  const methods = fake.calls.map((call) => call.method);
  expect(methods.filter((method) => method.startsWith("evener/settings/agentsDoc/"))).toEqual([]);
});

// Switching hosts hands the section the new host's store, whose document may
// ALREADY be cached (this host was visited earlier in the session). The
// editor's own reset and its document sync then land in the same commit, and a
// sync that reads the draft and baseline still belonging to the host the user
// left reads the new document as "changed on disk" and blanks the editor.
test("switching to a host whose document is already cached shows that host's document", async () => {
  const fake = connectWithBeta({
    local: {
      "evener/settings/agentsDoc/get": () => CONTROLLER_DOC,
    },
    beta: {
      "evener/settings/agentsDoc/get": () => BETA_DOC,
    },
  });

  // Beta's file is already cached: an earlier visit to that host read it.
  await agentsDocStoreForHost("beta").getState().fetch();

  render(
    <>
      <Toast />
      <AgentsDocHostScope sectionId="agents-md" />
    </>,
  );
  await waitFor(() => expect(editor().value).toBe("# controller\n"));
  fireEvent.change(editor(), { target: { value: "# draft for this hub\n" } });
  expect(editor().value).toBe("# draft for this hub\n");

  // The switch happens with the pane mounted, so it is a React state update
  // and belongs inside act, as this file's other store-write test already does.
  act(() => setSettingsHost("beta"));

  await waitFor(() => expect(editor().value).toBe("# beta\n"));
  expectForwardedHost(fake, "beta");
  expect(screen.queryByRole("status")).toBeNull();
});
