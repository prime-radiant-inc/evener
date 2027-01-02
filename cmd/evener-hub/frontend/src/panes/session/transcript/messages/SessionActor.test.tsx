import type { ItemModel } from "@evener/appwire-client";
import { render, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { UserMessageView } from "./UserMessageItem";

const base: ItemModel = { id: "item_1", turnId: "turn_1", type: "userMessage", text: "same input" };
const managerRef = "local:manager-origin";

test("SessionActor uses actor kind to select the supplied speaker identity", () => {
  const speaker = "speaker-origin-data";
  const { rerender } = render(
    <UserMessageView item={{ ...base, actor: { kind: "human", managerRef } }} name={speaker} />,
  );
  expect(screen.getByText(speaker)).toBeTruthy();
  expect(screen.queryByText(managerRef, { exact: false })).toBeNull();
  expect(screen.queryByRole("link")).toBeNull();

  rerender(<UserMessageView item={{ ...base, actor: { kind: "manager", managerRef } }} name={speaker} />);
  expect(screen.getByRole("link", { name: new RegExp(managerRef) }).getAttribute("href")).toBe(
    "/s/local%3Amanager-origin",
  );
  expect(screen.queryByText(speaker)).toBeNull();

  const globalSender = screen.getByRole("link").textContent;
  rerender(
    <UserMessageView item={{ ...base, actor: { kind: "manager", managerRef, projectManager: true } }} name={speaker} />,
  );
  const projectSender = screen.getByRole("link", { name: new RegExp(managerRef) });
  expect(projectSender.getAttribute("href")).toBe("/s/local%3Amanager-origin");
  expect(projectSender.textContent).not.toBe(globalSender);

  rerender(<UserMessageView item={{ ...base, actor: { kind: "manager" } }} name={speaker} />);
  expect(screen.queryByRole("link")).toBeNull();
  expect(screen.queryByText(speaker)).toBeNull();
});
