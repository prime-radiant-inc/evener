// Shared test doubles and pane fixtures for the shell workspace test suites.
import type { DockviewApi } from "dockview-core";
import { type ComponentType, lazy } from "react";
import { expect } from "vitest";
import type { PaneDescriptor, PaneProps } from "./paneRegistry";
import { registerDockviewApi, workspaceStore } from "./workspace";

// A minimal DockviewApi double covering only what workspace.ts itself touches
// (toJSON/fromJSON/panels/activePanel/removePanel/clear). Tests use it in
// isolation from the real dockview library; DockHost's own tests
// (DockHost.test.tsx) exercise real dockview end to end.
export class FakeDockviewApi {
  panels: Array<{ id: string; params: unknown }> = [];
  activePanel: { id: string } | undefined = undefined;
  cleared = false;
  serialized: unknown = { fake: "layout" };
  fromJSONBehavior: (data: unknown) => void = () => {};

  toJSON(): unknown {
    return this.serialized;
  }

  fromJSON(data: unknown): void {
    this.fromJSONBehavior(data);
  }

  clear(): void {
    this.cleared = true;
    this.panels = [];
    this.activePanel = undefined;
  }

  removePanel(panel: { id: string }): void {
    this.panels = this.panels.filter((p) => p.id !== panel.id);
    if (this.activePanel?.id === panel.id) this.activePanel = undefined;
  }
}

export function asDockviewApi(fake: FakeDockviewApi): DockviewApi {
  return fake as unknown as DockviewApi;
}

export function restorePanels(panels: Record<string, unknown>): void {
  const fake = new FakeDockviewApi();
  fake.fromJSONBehavior = (data) => {
    const layout = data as { panels?: Record<string, { params?: unknown }> };
    fake.panels = Object.entries(layout.panels ?? {}).map(([id, panel]) => ({ id, params: panel.params }));
    const first = Object.keys(layout.panels ?? {})[0];
    fake.activePanel = first === undefined ? undefined : { id: first };
  };
  registerDockviewApi(asDockviewApi(fake));
  expect(workspaceStore.getState().restoreLayout({ panels })).toBe(true);
}

// A never-resolving lazy component: registry tests and openBeside/popOutPane
// never render a fixture pane, they only need a real PaneDescriptor shape.
// `component` must be a LazyExoticComponent per the locked PaneDescriptor
// shape - lazy() around a never-awaited dynamic import is enough.
export function fixtureDescriptor<P>(
  id: PaneDescriptor<P>["id"],
  overrides: Partial<PaneDescriptor<P>> = {},
): PaneDescriptor<P> {
  return {
    id,
    title: () => `title for ${id}`,
    component: lazy(() => new Promise<{ default: ComponentType<PaneProps<P>> }>(() => {})),
    ...overrides,
  };
}
