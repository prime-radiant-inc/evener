import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { expect, test, vi } from "vitest";
import { Switch } from "./index";

function ControlledSwitch(props: { onChange?: (checked: boolean) => void; disabled?: boolean }) {
  const [checked, setChecked] = useState(false);
  return (
    <Switch
      label="Notifications"
      checked={checked}
      disabled={props.disabled}
      onChange={(next) => {
        setChecked(next);
        props.onChange?.(next);
      }}
    />
  );
}

test("has role=switch", () => {
  render(<Switch label="Notifications" checked={false} onChange={() => {}} />);
  expect(screen.getByRole("switch")).toBeTruthy();
});

test("aria-checked reflects checked=false", () => {
  render(<Switch label="Notifications" checked={false} onChange={() => {}} />);
  expect(screen.getByRole("switch").getAttribute("aria-checked")).toBe("false");
});

test("aria-checked reflects checked=true", () => {
  render(<Switch label="Notifications" checked={true} onChange={() => {}} />);
  expect(screen.getByRole("switch").getAttribute("aria-checked")).toBe("true");
});

test("the visible label is the switch's accessible name", () => {
  render(<Switch label="Notifications" checked={false} onChange={() => {}} />);
  expect(screen.getByRole("switch", { name: "Notifications" })).toBeTruthy();
  expect(screen.getByText("Notifications")).toBeTruthy();
});

test("clicking toggles from false to true", async () => {
  const user = userEvent.setup();
  const onChange = vi.fn();
  render(<ControlledSwitch onChange={onChange} />);
  await user.click(screen.getByRole("switch"));
  expect(onChange).toHaveBeenCalledWith(true);
  expect(screen.getByRole("switch").getAttribute("aria-checked")).toBe("true");
});

test("clicking again toggles back from true to false", async () => {
  const user = userEvent.setup();
  render(<ControlledSwitch />);
  const toggle = screen.getByRole("switch");
  await user.click(toggle);
  await user.click(toggle);
  expect(toggle.getAttribute("aria-checked")).toBe("false");
});

test("Space toggles the switch", async () => {
  const user = userEvent.setup();
  const onChange = vi.fn();
  render(<ControlledSwitch onChange={onChange} />);
  screen.getByRole("switch").focus();
  await user.keyboard(" ");
  expect(onChange).toHaveBeenCalledWith(true);
});

test("Enter toggles the switch", async () => {
  const user = userEvent.setup();
  const onChange = vi.fn();
  render(<ControlledSwitch onChange={onChange} />);
  screen.getByRole("switch").focus();
  await user.keyboard("{Enter}");
  expect(onChange).toHaveBeenCalledWith(true);
});

test("disabled blocks toggling", async () => {
  const user = userEvent.setup();
  const onChange = vi.fn();
  render(<ControlledSwitch onChange={onChange} disabled />);
  await user.click(screen.getByRole("switch"));
  expect(onChange).not.toHaveBeenCalled();
});

test("clicking the visible label also toggles the switch", async () => {
  const user = userEvent.setup();
  const onChange = vi.fn();
  render(<ControlledSwitch onChange={onChange} />);
  await user.click(screen.getByText("Notifications"));
  expect(onChange).toHaveBeenCalledWith(true);
  expect(screen.getByRole("switch").getAttribute("aria-checked")).toBe("true");
});

test("disabled blocks toggling via the visible label too", async () => {
  const user = userEvent.setup();
  const onChange = vi.fn();
  render(<ControlledSwitch onChange={onChange} disabled />);
  await user.click(screen.getByText("Notifications"));
  expect(onChange).not.toHaveBeenCalled();
});

// A refusal has to keep the keyboard: the click that starts a toggle makes the
// very switch it was made on unavailable, and a natively disabled control
// cannot hold focus (Chrome drops it to <body>), which forced the surface to put
// focus back elsewhere and scroll there - the jump users saw. `pending` is that
// refusal; it keeps the control focusable while toggle() blocks the activation.
test("pending is a refusal: the control keeps focus and blocks activation", async () => {
  const onChange = vi.fn();
  render(<Switch label="Notifications" checked={false} onChange={onChange} pending />);
  const toggle = screen.getByRole("switch") as HTMLButtonElement;
  expect(toggle.getAttribute("aria-disabled")).toBe("true");
  expect(toggle.disabled).toBe(false); // not the native attribute

  toggle.focus();
  expect(document.activeElement).toBe(toggle);

  await userEvent.setup().click(toggle);
  expect(onChange).not.toHaveBeenCalled();
  expect(document.activeElement).toBe(toggle);
});

test("disabled is the native attribute: inert and out of the tab order", async () => {
  const onChange = vi.fn();
  render(<Switch label="Notifications" checked={false} onChange={onChange} disabled />);
  const toggle = screen.getByRole("switch") as HTMLButtonElement;
  expect(toggle.disabled).toBe(true);
  expect(toggle.getAttribute("aria-disabled")).toBeNull();

  toggle.focus();
  expect(document.activeElement).not.toBe(toggle);
  await userEvent.setup().click(toggle);
  expect(onChange).not.toHaveBeenCalled();
});

test("a description describes the switch without joining its name", () => {
  render(
    <Switch
      label="Notifications"
      checked={false}
      onChange={() => {}}
      description={<span data-testid="switch-detail">detail</span>}
    />,
  );
  const control = screen.getByRole("switch", { name: "Notifications" });
  const describedBy = control.getAttribute("aria-describedby");
  expect(describedBy).toBeTruthy();
  const description = document.getElementById(describedBy ?? "");
  expect(description?.contains(screen.getByTestId("switch-detail"))).toBe(true);
});

test("without a description the switch has no aria-describedby", () => {
  render(<Switch label="Notifications" checked={false} onChange={() => {}} />);
  expect(screen.getByRole("switch").hasAttribute("aria-describedby")).toBe(false);
});

test("clicking the description does not toggle the switch", async () => {
  const user = userEvent.setup();
  const onChange = vi.fn();
  render(
    <Switch
      label="Notifications"
      checked={false}
      onChange={onChange}
      description={<span data-testid="switch-detail">detail</span>}
    />,
  );
  await user.click(screen.getByTestId("switch-detail"));
  expect(onChange).not.toHaveBeenCalled();
});

test("is keyboard-focusable when enabled", () => {
  render(<Switch label="Notifications" checked={false} onChange={() => {}} />);
  const toggle = screen.getByRole("switch") as HTMLButtonElement;
  toggle.focus();
  expect(document.activeElement).toBe(toggle);
});

// Beautiful UI treatment (docs/superpowers/specs/2026-08-13-webui-
// beautiful-ui-retheme-design.md §6): the unchecked track sinks into
// --field instead of the generic --surface-2 raised-layer fill; the
// checked fill stays --accent (unchanged, so only the unchecked side is
// asserted here).
// The thumb crossing is the Move recipe (docs/web-ui/motion.md): transform on
// the hover budget, gated by reduced motion, across exactly the track's inner
// width less the thumb, both derived from the track's own size.
