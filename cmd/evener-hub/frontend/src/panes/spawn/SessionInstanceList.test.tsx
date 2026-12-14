import { hubInstance } from "@evener/appwire-client/testing/hubWireFixtures";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import { SessionInstanceList } from "./SessionInstanceList";

test("Advanced instance switches follow hub defaults and stay draft-scoped", async () => {
  const user = userEvent.setup();
  const onChange = vi.fn();
  render(
    <SessionInstanceList
      instances={[
        { ...hubInstance("openai"), name: "off", disabled: true },
        {
          ...hubInstance("openai"),
          name: "on",
          models: [{ id: "gpt-5" }, { id: "gpt-5-mini" }, { id: "old", disabled: true }],
        },
      ]}
      availableProviders={[
        { id: "openai", name: "OpenAI Codex", protocol: "openai-chat", auth: "bearer", implicit: true },
      ]}
      catalogModels={[
        { provider: "on", model: "gpt-5" },
        { provider: "on", model: "gpt-5-mini" },
      ]}
      selection={null}
      source="local"
      onChange={onChange}
    />,
  );
  const off = screen.getByRole("switch", { name: "off" });
  expect(off.getAttribute("aria-checked")).toBe("false");
  await user.click(off);
  expect(onChange).toHaveBeenCalledWith("off", true);
  expect(screen.getAllByText("OpenAI Codex")).toHaveLength(1);
  expect(screen.getByRole("switch", { name: "on" }).closest("li")?.textContent).toContain("gpt-5, gpt-5-mini");
  expect(screen.getByRole("switch", { name: "on" }).closest("li")?.textContent).not.toContain("old");
  expect(off.closest("li")?.textContent).not.toContain("gpt-5");
});

test("the inline model list uses the current scoped catalog", () => {
  render(
    <SessionInstanceList
      instances={[{ ...hubInstance("openai"), name: "Work", models: [{ id: "stale-model" }] }]}
      availableProviders={[]}
      catalogModels={[{ provider: "work", model: "fresh-model" }]}
      selection={null}
      source="local"
      onChange={() => {}}
    />,
  );
  expect(screen.getByRole("switch", { name: "Work" }).closest("li")?.textContent).toContain("fresh-model");
  expect(screen.getByRole("switch", { name: "Work" }).closest("li")?.textContent).not.toContain("stale-model");
});

test("an unusable Advanced instance has a disabled switch and settings link", () => {
  render(
    <SessionInstanceList
      instances={[{ ...hubInstance("openai"), name: "broken", loadError: "invalid" }]}
      availableProviders={[]}
      selection={null}
      source="buildbox"
      onChange={() => {}}
    />,
  );
  expect((screen.getByRole("switch", { name: "broken" }) as HTMLButtonElement).disabled).toBe(true);
  expect(screen.getByRole("link", { name: "disabled" }).getAttribute("href")).toBe(
    "/settings/credentials?host=buildbox",
  );
});
