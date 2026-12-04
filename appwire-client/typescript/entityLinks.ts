import { entityKindOf } from "./entityIds";
import { isValidTranscriptRef } from "./steeringNotifications";

export type EntityLink =
  | { kind: "job"; id: string }
  | { kind: "task"; id: number }
  | { kind: "agent"; id: string }
  | { kind: "session"; ref: string }
  | { kind: "watch"; id: string };

const POSITIVE_INT = /^[1-9]\d*$/;
const ENTITY_SCHEME = /^(?:job|task|agent|session):/i;

/** True when a link target uses one of the canonical entity URI schemes, even
 * if its payload is malformed (so callers can degrade it to inert text). */
export function hasEntityLinkScheme(href: string): boolean {
  return ENTITY_SCHEME.test(href.trim());
}

/** Parses canonical entity link targets (`job:`, `task:`, `agent:`, `session:`)
 * and scheme-less Evener entity IDs (`job_...`, `dlg_...`, `watch_...`). */
export function parseEntityLink(rawHref: string): EntityLink | undefined {
  const href = rawHref.trim();
  if (href === "") return undefined;

  const colon = href.indexOf(":");
  if (colon > 0) {
    const scheme = href.slice(0, colon).toLowerCase();
    const value = href.slice(colon + 1);
    switch (scheme) {
      case "job":
        return entityKindOf(value) === "job" ? { kind: "job", id: value } : undefined;
      case "task": {
        if (!POSITIVE_INT.test(value)) return undefined;
        const id = Number(value);
        return Number.isSafeInteger(id) && id > 0 ? { kind: "task", id } : undefined;
      }
      case "agent":
        return entityKindOf(value) === "delegate" ? { kind: "agent", id: value } : undefined;
      case "session":
        return isValidTranscriptRef(value) ? { kind: "session", ref: value } : undefined;
      default:
        return undefined;
    }
  }

  const kind = entityKindOf(href);
  if (kind === "job") return { kind: "job", id: href };
  if (kind === "delegate") return { kind: "agent", id: href };
  if (kind === "watch") return { kind: "watch", id: href };
  return undefined;
}
