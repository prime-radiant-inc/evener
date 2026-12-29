import type { AppwireClientLike, NavigationSectionResource } from "@evener/appwire-client";
import {
  applyDelta,
  decodeNavigationResponse,
  materializeNavigationResource,
  materializeSnapshot,
  type ResourceState,
} from "@evener/appwire-client/state/navigation";

// Invalidations can arrive after a click from a second reviewer. Read just
// the selected page, bypassing the cache without marking the visible page
// stale (which would unmount the control and cancel its own activation).
export async function verifyWaitingPage(client: AppwireClientLike, page: ResourceState<unknown>): Promise<Set<string>> {
  const { key } = page;
  if (key.kind !== "section" || key.section !== "needs_you") throw new Error("Invalid waiting page");
  const response = await client.request("evener/navigation/read", {
    representationVersion: 3,
    base: page.version,
    resource: "section",
    section: key.section,
    offset: key.offset,
    limit: key.limit,
  });
  const decoded = decodeNavigationResponse(key, page.version, response);
  if (
    decoded.status === "gone" ||
    decoded.version.generationId !== page.generationID ||
    decoded.version.revision < (page.loadedRevision ?? 0)
  )
    throw new Error("Waiting page changed generation or regressed");
  const data =
    decoded.status === "not_modified"
      ? page.data
      : decoded.status === "snapshot"
        ? materializeSnapshot(key, decoded)
        : page.normalized && materializeNavigationResource(applyDelta(page.normalized, decoded.delta, decoded.version));
  const { sessions } = data as NavigationSectionResource;
  return new Set(sessions.map((session) => session.ref));
}
