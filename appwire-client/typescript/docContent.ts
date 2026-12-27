// Session file previews, images, and downloads. The host supplies the
// origin and authenticated transport. See cmd/evener-hub/doc_serve.go.

export * from "./documentReadDemand";
export * from "./fileReferences";

import { sha256 } from "@noble/hashes/sha2.js";
import { bindServedPath, type FileReference, parseFileReference, type ServedRoots } from "./fileReferences";

export interface DocFileContent {
  text: string;
  binary: boolean;
  mediaType: string;
  truncated: boolean;
  sizeBytes: number;
  // The file's true total size in bytes, present only when the server
  // truncated it (from the X-Doc-Total-Size header). Lets the pane say
  // exactly how much was elided, not just that something was.
  totalBytes?: number;
  // The version this read served (S9): the sha256 of the whole file, from the
  // response's ETag. Absent from a hub without S9 and for a file too large to
  // hash (cmd/evener-hub/doc_serve.go docRevisionMaxBytes), so a caller falls
  // back to comparing what it was shown.
  revision?: string;
  // When the file was last modified, in Unix milliseconds (X-Doc-Modified-At).
  modifiedAt?: number;
  // When the caller named an expected content hash, how the read compared to
  // it: verified against the whole-file ETag revision or complete bytes,
  // mismatched, or unverified when neither was available.
  integrity?: DocFileIntegrity;
}

export type DocFileIntegrity = "verified" | "mismatch" | "unverified";

// Match docFileMaxBytes. Use X-Doc-Truncated to distinguish a partial
// read from a complete file of exactly this size.
export const DOC_FILE_MAX_BYTES = 512 * 1024;

// The /doc/image route refuses a file larger than this (outputImageMaxBytes in
// cmd/evener-hub/output_images.go), so a probe that failed for a file above
// this ceiling can never load and keeps its bounded raw fallback.
export const DOC_IMAGE_MAX_BYTES = 8 * 1024 * 1024;

export type DocFileErrorKind = "forbidden" | "not-found" | "host-unsupported" | "error";

// Keep the status so the reader can distinguish a refusal (403), a
// missing resource (404), and an unsupported remote read (501).
export class DocFileError extends Error {
  readonly kind: DocFileErrorKind;
  readonly status: number;
  constructor(kind: DocFileErrorKind, status: number) {
    super(`readDocFile: ${kind} (status ${status})`);
    this.name = "DocFileError";
    this.kind = kind;
    this.status = status;
  }
}

// DocResponseLike is the minimal response surface readDocFile reads. A real
// fetch Response satisfies it structurally, so a host adapter can hand one
// straight back while the package itself stays free of the DOM.
export interface DocResponseLike {
  ok: boolean;
  status: number;
  headers: { get(name: string): string | null };
  arrayBuffer(): Promise<ArrayBuffer>;
}

// The host authenticates document requests.
export type DocFetch = (url: string) => Promise<DocResponseLike>;

// Keep the owning hub's origin and transport together.
export interface DocPort {
  // The base the /doc routes hang off, with no trailing "/doc". The empty
  // string means same-origin, which is what the browser supplies: its URLs stay
  // the bare "/doc/..." paths the page has always requested.
  origin: string;
  fetch: DocFetch;
}

function errorKindForStatus(status: number): DocFileErrorKind {
  if (status === 403) return "forbidden";
  if (status === 404) return "not-found";
  if (status === 501) return "host-unsupported";
  return "error";
}

// Hub origins are typed by hand, so a trailing slash is ordinary input; dropping
// it here is what lets both "https://hub.test" and "https://hub.test/" produce
// one well-formed href. The same-origin empty base passes through unchanged.
function docBase(origin: string): string {
  return origin.replace(/\/+$/, "");
}

// Escape the session and the captured path. Pass any leading query fields with a trailing &.
function docSessionURL(origin: string, route: string, session: string, path: string, leading = ""): string {
  return `${docBase(origin)}/doc/${route}?${leading}session=${encodeURIComponent(session)}&path=${encodeURIComponent(path)}`;
}

// Build the bounded preview URL for this session and path.
export function docFileRawURL(origin: string, session: string, path: string): string {
  return docSessionURL(origin, "file", session, path, "format=raw&");
}

// Read a text or binary preview. Count the bytes received and use
// X-Doc-Total-Size for the full size of a truncated file. A hash
// comparison needs a whole-file revision or a complete response.
export async function readDocFile(
  session: string,
  path: string,
  port: DocPort,
  options?: { expectedSha?: string },
): Promise<DocFileContent> {
  const res = await port.fetch(docFileRawURL(port.origin, session, path));
  if (!res.ok) {
    throw new DocFileError(errorKindForStatus(res.status), res.status);
  }
  const contentType = res.headers.get("Content-Type") ?? "";
  const binary = contentType.startsWith("application/octet-stream");
  const mediaType = contentType.split(";")[0]?.trim() ?? "";
  const buf = await res.arrayBuffer();
  const sizeBytes = buf.byteLength;
  const truncated = res.headers.get("X-Doc-Truncated") === "true";
  const totalHeader = res.headers.get("X-Doc-Total-Size");
  const parsedTotal = totalHeader === null ? Number.NaN : Number.parseInt(totalHeader, 10);
  const totalBytes = Number.isFinite(parsedTotal) ? parsedTotal : undefined;
  const text = binary ? "" : new TextDecoder().decode(buf);
  const revision = etagRevision(res.headers.get("ETag"));
  const modifiedAt = Number(res.headers.get("X-Doc-Modified-At") ?? Number.NaN);
  let integrity: DocFileIntegrity | undefined;
  if (options?.expectedSha !== undefined) {
    const actual = revision ?? (!truncated ? await sha256Hex(buf) : undefined);
    integrity = compareSha(actual, options.expectedSha);
  }
  return {
    text,
    binary,
    mediaType,
    truncated,
    sizeBytes,
    totalBytes,
    ...(revision === undefined ? {} : { revision }),
    ...(Number.isSafeInteger(modifiedAt) && modifiedAt > 0 ? { modifiedAt } : {}),
    ...(integrity === undefined ? {} : { integrity }),
  };
}

function toHex(bytes: Uint8Array): string {
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
}

async function sha256Hex(buffer: ArrayBuffer): Promise<string> {
  const subtle = globalThis.crypto?.subtle;
  if (subtle !== undefined) {
    return toHex(new Uint8Array(await subtle.digest("SHA-256", buffer)));
  }
  // Plain-HTTP LAN/tailnet hubs are not a secure context, so the browser
  // exposes no crypto.subtle; hash with the pinned pure-JS implementation.
  return toHex(sha256(new Uint8Array(buffer)));
}

function compareSha(actual: string | undefined, expected: string): DocFileIntegrity {
  if (actual === undefined) return "unverified";
  return actual === expected ? "verified" : "mismatch";
}

/** How complete downloaded bytes compare against an attachment's SHA-256. */
export async function docBytesIntegrity(bytes: ArrayBuffer, expectedSha: string): Promise<DocFileIntegrity> {
  return compareSha(await sha256Hex(bytes), expectedSha);
}

// etagRevision reads the revision out of an ETag. The hub sends the whole
// file's sha256 as a strong tag (cmd/evener-hub/doc_serve.go writeDocFileRaw),
// so only a quoted 64-character lowercase hex tag names one; a weak tag, or any
// other, is no information.
function etagRevision(etag: string | null): string | undefined {
  return /^"([0-9a-f]{64})"$/.exec(etag?.trim() ?? "")?.[1];
}

// Build the session image URL for this path.
export function docImageURL(origin: string, session: string, path: string): string {
  return docSessionURL(origin, "image", session, path);
}

export function docImageReadURL(origin: string, session: string, readTarget: string, generation: string): string {
  return `${docImageURL(origin, session, readTarget)}&read=${encodeURIComponent(generation)}`;
}

// Request the entire file. For a staged upload, suggest its display
// name and keep the absolute stage path as the read target.
export function docDownloadURL(origin: string, session: string, path: string, name = path): string {
  const url = docSessionURL(origin, "file", session, path, "format=download&");
  const display = filenameOf(name);
  return display === filenameOf(path) ? url : `${url}&name=${encodeURIComponent(display)}`;
}

// Use the last nonempty component as the tab label.
export function filenameOf(path: string): string {
  return (
    path
      .split("/")
      .filter((segment) => segment.length > 0)
      .at(-1) ?? path
  );
}

// The reader renders .md and .markdown files as Markdown.
export function isMarkdownPath(path: string): boolean {
  return /\.(?:md|markdown)$/i.test(path);
}

// isImagePath reports whether a path is an image the hub's /doc/image route
// serves (output_images.go): png, jpeg, gif and webp. SVG is left out there
// as an XSS guard, so an .svg opens as a file, its source shown as text.
export function isImagePath(path: string): boolean {
  return /\.(?:png|jpe?g|gif|webp)$/i.test(path);
}

// Decode the absolute path in a file URL with an empty host or localhost.
// Leave containment and root selection to bindServedPath.
export function fileURLToPath(fileURL: string): string {
  const match = /^file:\/\/(?:localhost)?(\/[^?#]*)/i.exec(fileURL.trim());
  if (!match?.[1]) return "";
  try {
    return decodeURIComponent(match[1]);
  } catch {
    return "";
  }
}

// Try a Markdown destination first, then an absolute file URL. Either
// may name a file in the working, artifacts, or scratch directory.
export function resolveFileLink(href: string, cwd: string, served: ServedRoots | undefined): FileReference | undefined {
  const reference = parseFileReference(href, "link", cwd, served);
  if (reference !== undefined) return reference;
  const filePath = fileURLToPath(href);
  return filePath === "" ? undefined : bindServedPath(filePath, cwd, served);
}

// Express a path relative to the working directory. For a document
// link with additional served roots, use resolveFileLink.
export function cwdRelative(filePath: string, cwd: string): string | undefined {
  const p = filePath.trim();
  if (p === "" || cwd === "") return undefined;
  if (!p.startsWith("/")) {
    return p.split("/").includes("..") ? undefined : p;
  }
  const prefix = cwd.endsWith("/") ? cwd : `${cwd}/`;
  if (!p.startsWith(prefix)) return undefined;
  // The folder itself (with or without its trailing slash) is not a file, and
  // a ".." segment could climb back out of it.
  const rel = p.slice(prefix.length);
  return rel === "" || rel.split("/").includes("..") ? undefined : rel;
}
