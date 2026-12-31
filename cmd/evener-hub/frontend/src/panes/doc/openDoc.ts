// The one document opener used by file/image producers. It binds the reference
// to the source session, retains the exact source pane for Back, and routes the
// deduplicated document through the real openBeside action.
import { bindAttachedFilePath, bindFilePath, type FileReference, isImagePath } from "@evener/appwire-client/docContent";
import * as paneActions from "../../shell/paneActions";
import {
  documentPaneState,
  type OpenPaneRecord,
  presentedPanes,
  recordDocumentPaneState,
  sourcePaneSessionRef,
  workspaceStore,
} from "../../shell/workspace";
import { zoomPaneCoversConversation } from "../zoom/cascadeCoverage";
// Importing the opener registers the "doc" pane type (side effect of ./index):
// every producer that can open a doc pane already imports this module, so the
// pane is guaranteed registered before openDocBeside routes it through dockview.
import "./index";

export interface DocParams {
  session: string;
  path: string;
  /** Which root `path` is relative to, for a document the session's working
   * directory does not contain. Absent means the working directory, the only
   * root a document pane knew before retained artifacts were linkable. The
   * params outlive the pane's in-memory reference (a restored workspace
   * rebuilds it from params alone), so `path` and `root` together are what
   * let the pane read the same file again after a reload. */
  root?: "artifacts" | "scratch" | "attached";
  /** The exact retained file this pane opened, as an absolute path, under the
   * root that names it (`artifactTarget` for artifacts, `scratchTarget` for
   * scratch). `path` is relative to `root`, and a stable session ref can
   * outlive the session it named (Clear moves the ref to a new session), so a
   * restored pane needs the concrete target: binding `path` against the
   * replacement session's directory would quietly show a different file of
   * the same name. The pane refuses instead when the target is no longer
   * inside the directory the ref now names. */
  artifactTarget?: string;
  scratchTarget?: string;
  /** The absolute stage target of a composer upload. An upload lives outside
   * every served root, so `path` is its display name and this target is what
   * the pane reads; restoring rebinds this target directly. */
  attachedTarget?: string;
  /** The upload is shown as a file even when its name could render inline
   * (an image over the inline byte cap). */
  forceFile?: boolean;
  /** The staged upload's projected content hash, verified when the pane reads. */
  expectedSha?: string;
  kind: "file" | "image";
}

export interface DocumentOpenRequest {
  readonly session: string;
  readonly reference: FileReference;
  readonly sourcePaneId: string;
}

/** The published HTML artifact a conversation is showing. It carries the
 * resolved owning session and display ID rather than a URL, so a restored tab
 * rebuilds the same authorized read instead of trusting a stale address. */
export interface SnapshotParams {
  readonly kind: "snapshot";
  readonly session: string;
  readonly owner: string;
  readonly displayID: string;
  readonly path: string;
}

export type DocPaneParams = DocParams | SnapshotParams;

function paneOwnsSession(pane: OpenPaneRecord, session: string): boolean {
  // An embedded cascade column has no pane of its own: the zoom pane
  // hosting the conversation owns the request when its cascade covers the
  // session.
  if (pane.type === "sessionZoom") return zoomPaneCoversConversation(pane, session);
  if (pane.type !== "session" && pane.type !== "transcript") return false;
  return sourcePaneSessionRef(pane) === session;
}

function isRequestedDocument(pane: OpenPaneRecord, params: DocPaneParams): boolean {
  if (pane.type !== "doc") return false;
  if (params.kind === "snapshot") {
    const candidate = pane.params as Partial<SnapshotParams>;
    return (
      candidate.kind === "snapshot" &&
      candidate.session === params.session &&
      candidate.owner === params.owner &&
      candidate.displayID === params.displayID
    );
  }
  const candidate = pane.params as Partial<DocParams>;
  return (
    candidate.session === params.session &&
    candidate.path === params.path &&
    candidate.kind === params.kind &&
    (candidate.root ?? undefined) === (params.root ?? undefined) &&
    // The target is part of what a document is, not decoration: two reports
    // with the same name in different sessions are different documents, and
    // matching them would let one pane overwrite the other's saved target.
    (candidate.artifactTarget ?? undefined) === (params.artifactTarget ?? undefined) &&
    (candidate.scratchTarget ?? undefined) === (params.scratchTarget ?? undefined) &&
    (candidate.attachedTarget ?? undefined) === (params.attachedTarget ?? undefined) &&
    (candidate.forceFile ?? undefined) === (params.forceFile ?? undefined) &&
    (candidate.expectedSha ?? undefined) === (params.expectedSha ?? undefined)
  );
}

export function openDocBeside(request: DocumentOpenRequest): void {
  const root = request.reference.root;
  let reference: FileReference | undefined;
  if (root === "attached") {
    // A composer upload's target is already absolute and outside every served
    // root, so it is rebound from that target rather than from a working
    // directory it never had (`bindFilePath` refuses an empty cwd).
    reference = bindAttachedFilePath(request.reference.readTarget, request.reference.path, {
      forceFile: request.reference.forceFile,
      expectedSha: request.reference.expectedSha,
    });
  } else {
    const path = request.reference.provenance === "absolute" ? request.reference.readTarget : request.reference.path;
    const bound = bindFilePath(path, request.reference.cwd);
    // The recorded reference must keep saying which root it came from. DocPane
    // rebinds against the session cwd once the thread's cwd differs from a
    // retained root's directory, so a reference that lost the marker would be
    // re-recorded pointing into the working tree.
    reference = bound && root !== undefined ? { ...bound, root } : bound;
  }
  if (!reference) return;
  const params: DocParams = {
    session: request.session,
    // Both roots store the path relative to their own root, so a document
    // records the same path the reference does and the shell's companion
    // check compares like with like.
    path: reference.path,
    ...(root === "artifacts" ? { root, artifactTarget: reference.readTarget } : {}),
    ...(root === "scratch" ? { root, scratchTarget: reference.readTarget } : {}),
    ...(root === "attached" ? { root, attachedTarget: reference.readTarget } : {}),
    ...(root === "attached" && reference.forceFile === true ? { forceFile: true } : {}),
    ...(root === "attached" && reference.expectedSha !== undefined ? { expectedSha: reference.expectedSha } : {}),
    kind: reference.forceFile === true ? "file" : isImagePath(reference.path) ? "image" : "file",
  };
  openBesideInPlace(params, request.sourcePaneId, reference);
}

export function openSnapshotBeside(params: SnapshotParams, sourcePaneId: string): void {
  openBesideInPlace(params, sourcePaneId, undefined);
}

// Origin resolution, promotion, deduplication and Back are one rule for every
// document producer; only the file binder and the retained reference differ.
function openBesideInPlace(params: DocPaneParams, sourcePaneId: string, reference: FileReference | undefined): void {
  const workspace = workspaceStore.getState();
  const presented = presentedPanes(workspace.panes);
  const requestedOrigin = presented.find((pane) => pane.id === sourcePaneId);
  const requestedDocumentOrigin =
    requestedOrigin?.type === "doc" ? documentPaneState(requestedOrigin)?.origin : undefined;
  const sourceOwner =
    requestedOrigin && paneOwnsSession(requestedOrigin, params.session)
      ? requestedOrigin
      : requestedDocumentOrigin !== undefined &&
          presented.includes(requestedDocumentOrigin) &&
          paneOwnsSession(requestedDocumentOrigin, params.session)
        ? requestedDocumentOrigin
        : undefined;
  const origin =
    sourceOwner ??
    presented.find((pane) => pane.type === "session" && paneOwnsSession(pane, params.session)) ??
    presented.find((pane) => pane.type === "transcript" && paneOwnsSession(pane, params.session));
  const existingDocument = presented.find((pane) => isRequestedDocument(pane, params));
  if (existingDocument) {
    const previous = documentPaneState(existingDocument);
    // Publish a changed binding before openBeside focuses the reused pane, so
    // consumers never observe the newly focused document with its old source.
    recordDocumentPaneState(existingDocument, {
      reference,
      origin,
      reopen: previous === undefined ? 0 : previous.reopen + 1,
    });
  }
  // A cascade origin keeps its secondary slot: promoting the inspection into
  // main would break "main is the routed session" for the origin
  // conversation and let the next primary navigation replace the whole
  // cascade. The document opens beside the zoom either way; conversation
  // origins still take main so the document lands beside its source.
  if (origin && origin.type !== "sessionZoom") workspace.promotePane(origin.id);
  // A snapshot is the same document when owner and display ID match, whatever
  // label its params carry, so focus the matched pane with the params it has.
  paneActions.openBeside({ type: "doc", params: existingDocument ? existingDocument.params : params });
  if (existingDocument) return;
  const document = presentedPanes(workspaceStore.getState().panes).find((pane) => isRequestedDocument(pane, params));
  if (!document) return;
  recordDocumentPaneState(document, {
    reference,
    origin,
    reopen: 0,
  });
}
