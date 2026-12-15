import { isValidTranscriptRef } from "@evener/appwire-client";
import {
  bindArtifactPath,
  bindAttachedFilePath,
  bindFilePath,
  bindScratchPath,
} from "@evener/appwire-client/docContent";
import { type DocumentOpenRequest, openDocBeside } from "./openDoc";

const PREFIX = "#doc:";
type DocDeepLink = Omit<DocumentOpenRequest, "sourcePaneId">;

// The clean URL carries only session and document identity; the opening tab's
// own origin-scoped credential authorizes the read.
export function docDeepLinkURL({ session, reference }: DocDeepLink): string {
  const payload = {
    session,
    path: reference.path,
    cwd: reference.cwd,
    root: reference.root,
    readTarget: reference.provenance === "absolute" ? reference.readTarget : undefined,
    forceFile: reference.forceFile,
  };
  return `/s/${encodeURIComponent(session)}${PREFIX}${encodeURIComponent(JSON.stringify(payload))}`;
}

// Re-run the transcript's binders so a shared URL names only a document the
// doc pane could have opened locally.
export function openDocDeepLink(hash: string): boolean {
  if (!hash.startsWith(PREFIX)) return false;
  try {
    const p = JSON.parse(decodeURIComponent(hash.slice(PREFIX.length))) as Record<string, unknown>;
    if (
      typeof p.session !== "string" ||
      !isValidTranscriptRef(p.session) ||
      typeof p.path !== "string" ||
      typeof p.cwd !== "string"
    ) {
      return false;
    }
    const { session, path, cwd } = p;
    const target = typeof p.readTarget === "string" ? p.readTarget : path;
    const reference =
      p.root === "attached"
        ? typeof p.readTarget === "string"
          ? bindAttachedFilePath(p.readTarget, path, { forceFile: p.forceFile === true })
          : undefined
        : p.root === "artifacts"
          ? bindArtifactPath(target, cwd)
          : p.root === "scratch"
            ? bindScratchPath(target, cwd)
            : p.root === undefined
              ? bindFilePath(target, cwd)
              : undefined;
    if (!reference) return false;
    openDocBeside({ session, reference, sourcePaneId: "" });
    return true;
  } catch {
    return false;
  }
}
