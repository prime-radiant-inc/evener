import type { ItemModel, Thread, TurnModel } from "@evener/appwire-client";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test } from "vitest";
import { installLocalStorage, MemoryStorage } from "../../../../storageTestUtils";
import { connectFakeClient } from "../../../../testing/connectionTestUtils";
import { readDraft, writeDraft } from "../../composer/draft";
import { UserMessageItem } from "./UserMessageItem";

// The hub answers a repeated fork with the session the first request made, so
// its composer may already hold what the person wrote there.
test("a fork the hub returns again keeps the draft already in it", async () => {
  installLocalStorage(new MemoryStorage());
  const child = { id: "child", evener: { ref: "local:child" } } as unknown as Thread;
  const fake = connectFakeClient("ready", (client) => {
    client.on("thread/fork", () => ({ thread: child, originalInput: "original" }));
  });
  writeDraft("local:child", "written since");
  const turn: TurnModel = { id: "turn_1", status: "completed", items: [] };
  const item: ItemModel = { id: "item_1", turnId: "turn_1", type: "userMessage", text: "original", transcriptKey: "k" };
  render(<UserMessageItem item={item} turn={turn} live={false} sessionRef="local:parent" />);
  const fork = screen.getByRole("button", { name: /fork/i });
  await userEvent.setup().click(fork);
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/fork")).toBe(true));
  await waitFor(() => expect(fork.hasAttribute("disabled")).toBe(false));
  expect(readDraft("local:child")).toBe("written since");
});
