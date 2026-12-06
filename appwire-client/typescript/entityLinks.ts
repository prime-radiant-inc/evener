// Parses Markdown link targets that name an Evener entity. The id grammar is
// entityIds.ts's (the server is authoritative); this module only decides which
// scheme or raw id shape maps to which navigation target. Callers treat an
// undefined result as "not an entity link" and leave the href alone.
import { entityKindOf } from "./entityIds";
import { isValidTranscriptRef } from "./steeringNotifications";

export const ENTITY_LINK_SCHEMES = ["job", "task", "agent", "session"] as const;
export type EntityLinkScheme = (typeof ENTITY_LINK_SCHEMES)[number];

export type EntityLinkTarget =
  | { readonly kind: "job"; readonly id: string }
  | { readonly kind: "task"; readonly id: number }
  | { readonly kind: "agent"; readonly id: string }
  | { readonly kind: "session"; readonly ref: string }
  | { readonly kind: "watch"; readonly id: string };

// Whitespace and control characters would split a Markdown destination or
// smuggle a second target past a renderer that only trims edges, so a link
// carrying either is never an entity target.
const WHITESPACE_OR_CONTROL = /[\s\p{Cc}]/u;
const TASK_ID = /^[1-9]\d*$/;

export function isEntityLinkScheme(href: string): boolean {
  const scheme = href.trim().toLowerCase();
  return ENTITY_LINK_SCHEMES.some((name) => scheme.startsWith(`${name}:`));
}

export function parseEntityLink(href: string): EntityLinkTarget | undefined {
  if (href === "" || WHITESPACE_OR_CONTROL.test(href)) return undefined;
  const separator = href.indexOf(":");
  if (separator >= 0) {
    const scheme = href.slice(0, separator).toLowerCase();
    const payload = href.slice(separator + 1);
    switch (scheme) {
      case "job":
        return entityKindOf(payload) === "job" ? { kind: "job", id: payload } : undefined;
      case "agent":
        return entityKindOf(payload) === "delegate" ? { kind: "agent", id: payload } : undefined;
      case "task": {
        if (!TASK_ID.test(payload)) return undefined;
        const id = Number(payload);
        return Number.isSafeInteger(id) ? { kind: "task", id } : undefined;
      }
      case "session":
        return isValidTranscriptRef(payload) ? { kind: "session", ref: payload } : undefined;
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
