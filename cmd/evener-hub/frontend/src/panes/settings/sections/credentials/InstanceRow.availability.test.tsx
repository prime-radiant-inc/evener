import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import { instance } from "./credentialsTestUtils";
import { InstanceRow } from "./InstanceRow";

test("a local row has a left switch and a separate edit action", async () => {
  const user = userEvent.setup();
  const onDisabledChange = vi.fn();
  const onSelect = vi.fn();
  const { container } = render(
    <InstanceRow
      instance={instance({ name: "work", providerId: "openai", disabled: true })}
      onDisabledChange={onDisabledChange}
      onSelect={onSelect}
    />,
  );
  const toggle = screen.getByRole("switch", { name: "work" });
  expect(toggle.getAttribute("aria-checked")).toBe("false");
  await user.click(toggle);
  expect(onDisabledChange).toHaveBeenCalledWith(false);
  await user.click(screen.getByRole("button", { name: "Edit work" }));
  expect(onSelect).toHaveBeenCalledTimes(1);
  expect(onDisabledChange).toHaveBeenCalledTimes(1);
  expect(screen.queryByRole("img")).toBeNull();
  const row = container.querySelector("li");
  if (!row) throw new Error("missing instance row");
  expect(row.compareDocumentPosition(toggle) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
});

test("pending refuses a duplicate availability write without losing keyboard focus", async () => {
  const user = userEvent.setup();
  const onDisabledChange = vi.fn();
  render(
    <InstanceRow
      instance={instance({ name: "work", providerId: "openai" })}
      onDisabledChange={onDisabledChange}
      onSelect={() => {}}
      pending
    />,
  );
  const toggle = screen.getByRole("switch", { name: "work" });
  await user.click(toggle);
  expect(onDisabledChange).not.toHaveBeenCalled();
  expect(toggle.getAttribute("aria-disabled")).toBe("true");
});

test("provider-file write refusal and broken rows disable availability", () => {
  const { rerender } = render(
    <InstanceRow
      instance={instance({ name: "work", providerId: "openai" })}
      onDisabledChange={() => {}}
      onSelect={() => {}}
      writesRefused
    />,
  );
  expect((screen.getByRole("switch") as HTMLButtonElement).disabled).toBe(true);
  rerender(
    <InstanceRow
      instance={instance({ name: "work", providerId: "openai", loadError: "invalid" })}
      onDisabledChange={() => {}}
      onSelect={() => {}}
    />,
  );
  expect((screen.getByRole("switch") as HTMLButtonElement).disabled).toBe(true);
});

test("remote rows remain passive and carry no availability switch", () => {
  render(<InstanceRow instance={instance({ name: "work", providerId: "openai" })} readOnly />);
  expect(screen.queryByRole("switch")).toBeNull();
  expect(screen.queryByRole("button")).toBeNull();
});
