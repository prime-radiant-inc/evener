import type { ThreadModel } from "@evener/appwire-client";

/**
 * Splits an overlay into durable notices and volatile live entries. Only a
 * notice may be written beside an outline; a streamed reply or running tool
 * repaints from RAM and never reaches durable storage.
 */
export function filterOverlayNotices(
  overlay: ThreadModel["overlay"] | undefined,
  keepNotice: boolean,
): NonNullable<ThreadModel["overlay"]> {
  return Object.fromEntries(
    Object.entries(overlay ?? {}).filter(([, entry]) => (entry?.kind === "notice") === keepNotice),
  ) as NonNullable<ThreadModel["overlay"]>;
}
