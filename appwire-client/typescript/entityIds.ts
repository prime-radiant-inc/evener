// Mirrors identifier/job.go, identifier/uuid.go, identifier/domains.go. The
// server is authoritative; this module is pinned to it and its tests use the
// same golden ids.
export type EntityKind = "job" | "delegate" | "watch";

export interface EntityIdMatch {
  kind: EntityKind;
  id: string;
  start: number;
  end: number;
}

const BASE62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
const BASE62_SET = new Set(BASE62.split(""));
const UUID_WIDTH = 22;
const JOB_SUFFIX = 12;

function isBase62Run(value: string): boolean {
  for (const ch of value) if (!BASE62_SET.has(ch)) return false;
  return true;
}

// Decodes base62 to bytes and enforces the UUIDv7 version/variant bits the
// server checks (ValidateUUIDv7Payload). Anything that does not decode to
// <=128 bits, or is not version 7 / RFC4122 variant, is not an id.
function isUUIDv7Payload(payload: string): boolean {
  if (payload.length !== UUID_WIDTH || !isBase62Run(payload)) return false;
  let n = 0n;
  for (const ch of payload) n = n * 62n + BigInt(BASE62.indexOf(ch));
  if (n >> 128n !== 0n) return false;
  let version: number | undefined;
  let variant: number | undefined;
  for (let i = 15; i >= 0; i--) {
    const byte = Number(n & 0xffn);
    if (i === 6) version = byte >> 4;
    if (i === 8) variant = byte >> 6;
    n >>= 8n;
  }
  return version === 7 && variant === 2;
}

function isValidId(kind: EntityKind, id: string): boolean {
  if (kind === "delegate") return id.startsWith("dlg_") && isUUIDv7Payload(id.slice(4));
  if (kind === "watch") return id.startsWith("watch_") && isUUIDv7Payload(id.slice(6));
  if (!id.startsWith("job_")) return false;
  const owner = id.slice(4, 4 + UUID_WIDTH);
  const suffix = id.slice(5 + UUID_WIDTH);
  return (
    id.length === 5 + UUID_WIDTH + JOB_SUFFIX &&
    id[4 + UUID_WIDTH] === "_" &&
    isUUIDv7Payload(owner) &&
    isBase62Run(suffix)
  );
}

export function findEntityIds(text: string): EntityIdMatch[] {
  const out: EntityIdMatch[] = [];
  // Only whole ASCII words can be IDs. Leave payload and length checks to the shared validator.
  for (const match of text.matchAll(/\b(?:job|dlg|watch)_\w+\b/g)) {
    const id = match[0];
    const kind = entityKindOf(id);
    if (kind) out.push({ kind, id, start: match.index, end: match.index + id.length });
  }
  return out;
}

export function entityKindOf(id: string): EntityKind | undefined {
  if (isValidId("delegate", id)) return "delegate";
  if (isValidId("watch", id)) return "watch";
  if (isValidId("job", id)) return "job";
  return undefined;
}

export function jobOwnerSessionId(jobId: string): string | undefined {
  return isValidId("job", jobId) ? jobId.slice(4, 4 + UUID_WIDTH) : undefined;
}
