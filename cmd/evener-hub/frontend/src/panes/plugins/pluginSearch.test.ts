import { expect, test } from "vitest";
import { marketplaceMatchesQuery, pluginMatchesQuery } from "./pluginSearch";

// The searchable-fields convention: every row-search consumer inherits this
// one matcher's answer, so the fields each row shape searches are pinned here.

test("a catalog row matches on its name, description, or category", () => {
  const formatter = { name: "formatter", description: "Formats code", category: "tooling" };
  expect(pluginMatchesQuery(formatter, "form")).toBe(true);
  expect(pluginMatchesQuery(formatter, "formats")).toBe(true);
  expect(pluginMatchesQuery(formatter, "tool")).toBe(true);
  expect(pluginMatchesQuery(formatter, "linter")).toBe(false);
});

test("a catalog row without a description or category matches on its name alone", () => {
  const bare = { name: "formatter" };
  expect(pluginMatchesQuery(bare, "form")).toBe(true);
  expect(pluginMatchesQuery(bare, "formats")).toBe(false);
});

test("an installed entry matches on its plugin or marketplace name", () => {
  const entry = { plugin: "linter", marketplace: "acme-plugins" };
  expect(pluginMatchesQuery(entry, "lint")).toBe(true);
  expect(pluginMatchesQuery(entry, "acme")).toBe(true);
  expect(pluginMatchesQuery(entry, "tidy")).toBe(false);
});

test("a marketplace name matches on itself", () => {
  expect(marketplaceMatchesQuery("acme-plugins", "acme")).toBe(true);
  expect(marketplaceMatchesQuery("acme-plugins", "sosumi")).toBe(false);
});
