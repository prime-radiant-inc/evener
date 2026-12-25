// A pin made in this rail whose confirmation never came: the connection is lost
// between the hub's reply and the reads that would show the pin. What the rail
// shows afterwards is the hub's own list of sections, once it has been read.
import type { NavigationInvalidationTarget, NavigationSessionSummary } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, manifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { navigationInvalidatedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, test } from "vitest";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { initNavigation, navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { resetToastStoreForTests } from "../../widgets/toast/store";
import { ClientProvider } from "../clientContext";
import { Rail } from "./Rail";

beforeEach(() => {
  localStorage.clear();
  resetNavigationStoreForTests();
  resetToastStoreForTests();
});
afterEach(() => {
  cleanup();
  resetNavigationStoreForTests();
  resetConnectionStoreForTests();
});

const SECTION = "section-fixture";
const row: NavigationSessionSummary = {
  ref: "local:a",
  host_id: "local",
  session_id: "a",
  title: "row-fixture",
  project: "",
  state: "idle",
  kind: "session",
  live: true,
  children: [],
};

/** A hub with one live session and one empty pin section, whose connection
 * drops in the moment it confirms a pin. */
class PinHub {
  readonly client = new FakeClient("ready");
  sections = [{ id: SECTION, name: SECTION, count: 0 }];
  remaining = 0;
  catalogFails = false;
  private lost = false;
  private generation = "g1";
  private revision = 1;

  constructor() {
    this.client.on("evener/navigation/read", (params) => {
      if (this.lost) throw new Error("connection lost");
      return wireSnapshot(
        params,
        this.read(params.resource, params.sectionId),
        `"${this.generation}-${this.revision}"`,
        this.revision,
        this.generation,
      );
    });
    this.client.on("evener/session-pin/assign", () => {
      this.revision++;
      this.sections = [{ id: SECTION, name: SECTION, count: 1 }];
      this.lost = true;
      return {
        ok: true,
        changed: true,
        assignment: { sessionRef: row.ref, section: { id: SECTION, name: SECTION, memberCount: 1 } },
        navigation: { generation_id: this.generation, targets: this.targets() },
      };
    });
  }

  private targets(): NavigationInvalidationTarget[] {
    return [
      { kind: "manifest", revision: this.revision },
      { kind: "pin_catalog", revision: this.revision },
      { kind: "pin_section", sectionId: SECTION, revision: this.revision },
    ];
  }

  private read(resource: string, sectionID: string | undefined): unknown {
    switch (resource) {
      case "manifest":
        return manifest({
          sections: {
            live: { count: 1 },
            needs_you: { count: 0 },
            pin_sections: { count: this.sections.length + this.remaining },
          },
        });
      case "section":
        return { sessions: [row], remaining: 0 };
      case "pin_catalog":
        if (this.catalogFails) throw new Error("catalog read failed");
        return { pin_sections: this.sections, remaining: this.remaining };
      case "pin_section":
        if (!this.sections.some((section) => section.id === sectionID))
          throw new WireError("refused", -32014, { evenerErrorInfo: "actionUnavailable" });
        return { sessions: [row], remaining: 0 };
      default:
        throw new Error(`unexpected resource ${resource}`);
    }
  }

  /** The hub starts again and the page reconnects to it. */
  async returns(generation: string): Promise<void> {
    this.lost = false;
    this.generation = generation;
    this.revision = 1;
    const initialize = { ...(await this.client.connect()), navigation: capability(generation) };
    await act(async () => {
      this.client.emitStateChange("reconnecting");
      this.client.emitReady(initialize);
    });
    await settled();
  }

  /** Another device deletes the section while this page is connected. */
  async sectionDeletedElsewhere(): Promise<void> {
    this.revision++;
    this.sections = [];
    await act(async () =>
      this.client.emitNotification(
        navigationInvalidatedNotification({ generationId: this.generation, sequence: 1, targets: this.targets() }),
      ),
    );
    await settled();
  }
}

const settled = () =>
  waitFor(() => {
    const { manifest, resources } = navigationStore.getState();
    expect([manifest, ...resources.values()].filter((resource) => !resource || resource.loading)).toEqual([]);
  });
const shown = () => screen.queryByRole("heading", { name: SECTION }) !== null;
const rowsShown = () => document.querySelectorAll(`[data-session-ref="${row.ref}"]`).length;

async function pinnedWhileConnectionDrops(): Promise<PinHub> {
  const hub = new PinHub();
  await act(async () => {
    initNavigation(hub.client, capability("g1"));
  });
  render(
    <ClientProvider client={hub.client}>
      <Rail />
    </ClientProvider>,
  );
  await settled();
  expect(shown()).toBe(false);
  fireEvent.click(screen.getByRole("button", { name: new RegExp(row.title), expanded: false }));
  fireEvent.click(screen.getByRole("menuitem", { name: /^pin/i }));
  fireEvent.click(await screen.findByRole("button", { name: SECTION }));
  await waitFor(() => expect(shown()).toBe(true));
  await settled();
  return hub;
}

test("a pin the returning hub does not have leaves with its section", async () => {
  const hub = await pinnedWhileConnectionDrops();
  expect(rowsShown()).toBe(2);
  hub.sections = [];
  await hub.returns("g2");
  expect(shown()).toBe(false);
  expect(rowsShown()).toBe(1);
});

test.each([
  ["failed", (hub: PinHub) => (hub.catalogFails = true)],
  [
    "has more pages than were read",
    (hub: PinHub) => Object.assign(hub, { sections: [{ id: "z", name: "z", count: 0 }], remaining: 1 }),
  ],
])("a pin stays shown while the read of the section list %s, until the list is read whole", async (_case, script) => {
  const hub = await pinnedWhileConnectionDrops();
  hub.sections = [];
  script(hub);
  await hub.returns("g2");
  expect(shown()).toBe(true);
  Object.assign(hub, { sections: [], remaining: 0, catalogFails: false });
  await hub.returns("g3");
  expect(shown()).toBe(false);
});

test("a pin the returning hub kept stays shown until another device deletes its section", async () => {
  const hub = await pinnedWhileConnectionDrops();
  await hub.returns("g2");
  expect(shown()).toBe(true);
  await hub.sectionDeletedElsewhere();
  expect(shown()).toBe(false);
});
