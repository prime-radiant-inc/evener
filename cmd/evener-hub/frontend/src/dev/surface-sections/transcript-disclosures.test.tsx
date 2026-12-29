import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, test } from "vitest";
import { resetDisclosureStoreForTests } from "../../widgets/disclosure/disclosureStore";
import TranscriptDisclosuresSurfaceSection from "./transcript-disclosures";

afterEach(() => {
  cleanup();
  resetDisclosureStoreForTests();
});

test("folded transcript rows and intent groups use quiet disclosures", () => {
  const { container } = render(<TranscriptDisclosuresSurfaceSection />);
  const intentGroups = screen.getAllByTestId("intent-group");
  expect(intentGroups).toHaveLength(4);
  for (const group of intentGroups) expect(group.getAttribute("data-variant")).toBe("quiet");
  // Collapsed groups only mount their thoughts and steering steps on demand.
  expect(screen.getAllByTestId("steering-item")).toHaveLength(2);
  for (const group of intentGroups) {
    const summary = group.querySelector("summary");
    if (summary && !group.hasAttribute("open")) fireEvent.click(summary);
  }
  expect(
    screen.getAllByTestId("steering-item").filter((row) => row.closest('[data-testid="intent-group"]')),
  ).toHaveLength(4);
  const rows = [
    ...screen.getAllByTestId("steering-item"),
    ...screen.getAllByTestId("system-notice-scaffold"),
    ...screen.getAllByTestId("system-notice-group"),
    ...screen.getAllByTestId("think-block").map((block) => block.querySelector("details")),
    ...screen.getAllByTestId("notification-card").map((card) => card.querySelector("details")),
  ];
  expect(rows.length).toBe(28);
  for (const row of rows) expect(row?.getAttribute("data-variant")).toBe("quiet");
  // Nested disclosures (the raw notification payload) are not transcript rows.
  expect(container.querySelectorAll('details[data-variant="default"]')).toHaveLength(0);
});
