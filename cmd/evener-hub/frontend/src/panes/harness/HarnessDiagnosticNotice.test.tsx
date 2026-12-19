import type { HarnessDiagnostic } from "@evener/appwire-client";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import { HarnessDiagnosticNotice } from "./HarnessDiagnosticNotice";

const diagnostic = {
  id: "diag-1",
  launcher: "hub",
  class: "exited",
  headline: "HEADLINE-MARKER",
  nextStep: "NEXT-STEP-MARKER",
  elapsedMs: 10,
  exit: {},
  resolution: {},
} as HarnessDiagnostic;

test("shows the headline and next step it is given", () => {
  render(<HarnessDiagnosticNotice diagnostic={diagnostic} text="" data-testid="notice" />);
  const notice = screen.getByTestId("notice");
  expect(notice.textContent).toContain("HEADLINE-MARKER");
  expect(notice.textContent).toContain("NEXT-STEP-MARKER");
});

test("keeps harness output behind the disclosure", async () => {
  const user = userEvent.setup();
  const writeText = vi.spyOn(navigator.clipboard, "writeText");
  const { container } = render(<HarnessDiagnosticNotice diagnostic={diagnostic} text="STDERR-MARKER" />);
  expect(document.body.textContent).not.toContain("STDERR-MARKER");
  const summary = container.querySelector("summary");
  expect(summary).not.toBeNull();
  await user.click(summary as Element);
  expect(document.body.textContent).toContain("STDERR-MARKER");
  await user.click(within(container.querySelector("details") as HTMLElement).getByRole("button"));
  expect(writeText).toHaveBeenCalledExactlyOnceWith("STDERR-MARKER");
});

test("renders no disclosure without text", () => {
  const { container } = render(<HarnessDiagnosticNotice diagnostic={diagnostic} text="" />);
  expect(container.querySelector("summary")).toBeNull();
});

test("holds the opened report in a bounded scroll area", async () => {
  const user = userEvent.setup();
  const { container } = render(<HarnessDiagnosticNotice diagnostic={diagnostic} text="STDERR-MARKER" />);
  await user.click(container.querySelector("summary") as Element);
  const scroller = screen.getByTestId("harness-diagnostic-report");
  expect(scroller.textContent).toContain("STDERR-MARKER");
  expect(within(scroller).getByRole("button")).not.toBeNull();
});
