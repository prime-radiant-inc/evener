import { expect, test } from "vitest";
import type { NavigationReadParams } from "../../types.gen";
import {
  canonicalResourceKey,
  keyID,
  NAVIGATION_CATALOG_LIMIT,
  NAVIGATION_SECTION_LIMIT,
  navigationParamsToResourceKey,
  navigationViewScope,
} from "./types";

// The hub serves an omitted `limit` as the MAXIMUM for the resource's family,
// not one shared default: navigationReadPage in cmd/evener-hub/app_navigation.go
// starts from the maximum it is given and only narrows it when the caller
// names one, and its callers pass maxNavigationSectionRows (50) for section,
// pin_section, project_page and subagents and maxNavigationCatalogRows (100)
// for catalog and pin_catalog (cmd/evener-hub/navigation_projection.go). A
// client that defaults a catalog to 50 names a page the hub never served.
test("an omitted limit is the hub's maximum for that resource family", () => {
  expect(NAVIGATION_SECTION_LIMIT).toBe(50);
  expect(NAVIGATION_CATALOG_LIMIT).toBe(100);

  const limitOf = (params: NavigationReadParams) => {
    const key = navigationParamsToResourceKey(params);
    return "limit" in key ? key.limit : undefined;
  };
  expect(limitOf({ representationVersion: 3, resource: "section", section: "live" })).toBe(50);
  expect(limitOf({ representationVersion: 3, resource: "pin_section", sectionId: "pins" })).toBe(50);
  expect(limitOf({ representationVersion: 3, resource: "project_page", projectKey: "p", tier: "current" })).toBe(50);
  expect(limitOf({ representationVersion: 3, resource: "catalog", catalog: "projects" })).toBe(100);
  expect(limitOf({ representationVersion: 3, resource: "pin_catalog" })).toBe(100);
});

test("an explicit page wins over the maximum, and an unpaged resource carries none", () => {
  expect(
    navigationParamsToResourceKey({
      representationVersion: 3,
      resource: "catalog",
      catalog: "projects",
      offset: 100,
      limit: 25,
    }),
  ).toEqual({ kind: "catalog", catalog: "projects", offset: 100, limit: 25 });
  expect(navigationParamsToResourceKey({ representationVersion: 3, resource: "manifest" })).toEqual({
    kind: "manifest",
  });
  expect(navigationParamsToResourceKey({ representationVersion: 3, resource: "project", projectKey: "p" })).toEqual({
    kind: "project",
    projectKey: "p",
  });
  expect(navigationParamsToResourceKey({ representationVersion: 3, resource: "location", ref: "local:a" })).toEqual({
    kind: "location",
    ref: "local:a",
  });
});

// The default project order is "createdAt", and a request naming it must be
// the same key as one naming nothing: the default path keeps its existing
// cache key, view scope and wire params byte-for-byte. Only "lastActivity" is
// a distinct resource.
test("a project read's sortKey is canonical, and only lastActivity is distinct", () => {
  const atDefault = navigationParamsToResourceKey({ representationVersion: 3, resource: "project", projectKey: "p" });
  const atCreatedAt = navigationParamsToResourceKey({
    representationVersion: 3,
    resource: "project",
    projectKey: "p",
    sortKey: "createdAt",
  });
  const atLastActivity = navigationParamsToResourceKey({
    representationVersion: 3,
    resource: "project",
    projectKey: "p",
    sortKey: "lastActivity",
  });
  expect(atCreatedAt).toEqual(atDefault);
  expect(atLastActivity).toEqual({ kind: "project", projectKey: "p", sortKey: "lastActivity" });
  expect(keyID(canonicalResourceKey(atCreatedAt))).toBe(keyID(atDefault));
  expect(keyID(canonicalResourceKey(atLastActivity))).not.toBe(keyID(atDefault));
  expect(navigationViewScope(atDefault)).toBe(navigationViewScope(atCreatedAt));
  expect(navigationViewScope(atLastActivity)).toBe(`${navigationViewScope(atDefault)}/sort/lastActivity`);

  const page = (sortKey?: "createdAt" | "lastActivity") =>
    navigationParamsToResourceKey({
      representationVersion: 3,
      resource: "project_page",
      projectKey: "p",
      tier: "current",
      offset: 0,
      limit: 50,
      ...(sortKey ? { sortKey } : {}),
    });
  expect(page("createdAt")).toEqual(page());
  expect(page("lastActivity")).toEqual({ ...page(), sortKey: "lastActivity" });
  expect(canonicalResourceKey(page("createdAt") as never)).toEqual(page());
  expect(navigationViewScope(page("lastActivity"))).toBe(`${navigationViewScope(page())}/sort/lastActivity`);
});
