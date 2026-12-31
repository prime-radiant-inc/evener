import { hostIdOf, LOCAL_HOST, parentOf } from "@evener/appwire-client";
import {
  bindArtifactPath,
  bindAttachedFilePath,
  bindFilePath,
  bindScratchPath,
  DOC_FILE_MAX_BYTES,
  type DocFileContent,
  type DocFileErrorKind,
  type DocFileIntegrity,
  docBytesIntegrity,
  docDownloadURL,
  docImageReadURL,
  type FileReference,
  rebindFileReference,
  resolveFileLink,
  type ServedRoots,
} from "@evener/appwire-client/docContent";
import Upload from "lucide-react/icons/upload";
import { type MouseEvent as ReactMouseEvent, type ReactNode, useId, useLayoutEffect, useState } from "react";
import { iPhoneHost, tellIPhoneHost } from "../../shell/iPhoneHost";
import { PanelControls } from "../../shell/PanelControls";
import type { PaneProps } from "../../shell/paneRegistry";
import { usePaneVisible } from "../../shell/paneVisibility";
import { useIsMobile } from "../../shell/useIsMobile";
import { documentPaneState, recordDocumentPaneState, useWorkspaceStore, workspaceStore } from "../../shell/workspace";
import { useThreadsStore } from "../../stores/threads";
import { useThreadClaim } from "../../stores/useThreadModel";
import symbolStyles from "../../styles/actionSymbol.module.css";
import {
  Button,
  Chip,
  CopyButton,
  Dialog,
  EmptyState,
  InlineNotice,
  Markdown,
  PaneScaffold,
  SegmentedControl,
  Skeleton,
  ZoomableMedia,
} from "../../widgets";
import { CodeBlockPre } from "../../widgets/codeblock";
import { ICON_STROKE } from "../../widgets/internal/iconStroke";
import { requireClass } from "../../widgets/internal/requireClass";
import { SnapshotPane } from "../session/transcript/tools/displayHtml";
import { browserDocPort } from "./browserDocPort";
import { filenameOf, formatDocBytes, isMarkdownPath } from "./docFile";
import styles from "./docpane.module.css";
import { type DocPaneParams, type DocParams, openDocBeside } from "./openDoc";
import { useDocumentRead } from "./useDocumentRead";

const CLASS = {
  markdown: requireClass(styles.markdown, "docpane.module.css", "markdown"),
  image: requireClass(styles.image, "docpane.module.css", "image"),
  lightboxImg: requireClass(styles.lightboxImg, "docpane.module.css", "lightboxImg"),
  notice: requireClass(styles.notice, "docpane.module.css", "notice"),
  caption: requireClass(styles.caption, "docpane.module.css", "caption"),
  actions: requireClass(styles.actions, "docpane.module.css", "actions"),
};

const ERROR_COPY: Record<DocFileErrorKind, { title: string; hint: string }> = {
  forbidden: { title: "Access denied", hint: "This path is outside the session's working directory." },
  "not-found": { title: "File not available", hint: "This file was not found in the session's working directory." },
  "host-unsupported": {
    title: "Open it on the host",
    hint: "This session's host runs an older Evener that can't send its files here yet.",
  },
  error: { title: "Couldn't load file", hint: "The hub returned an unexpected error." },
};

const INTEGRITY_NOTICE: Partial<Record<DocFileIntegrity, string>> = {
  mismatch:
    "This file does not match the staged attachment's content hash. Its bytes may have changed since it was attached.",
  unverified: "This file could not be verified against the staged attachment's content hash.",
};

function downloadDocument(url: string, filename: string): void {
  // A transient anchor is the browser's own whole-file download: it keeps the
  // response out of the page (no navigation) and, for an ordinary document,
  // needs no blob round-trip.
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = filename;
  anchor.rel = "noopener";
  anchor.style.display = "none";
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
}

async function downloadVerifiedDocument(url: string, filename: string, expectedSha: string): Promise<void> {
  const response = await browserDocPort.fetch(url);
  if (!response.ok) throw new Error("The hub could not send this file for download.");
  const bytes = await response.arrayBuffer();
  const integrity = await docBytesIntegrity(bytes, expectedSha);
  if (integrity !== "verified") {
    throw new Error(
      integrity === "mismatch"
        ? "This file does not match the staged attachment's content hash, so it was not saved."
        : "This file could not be verified against the staged attachment's content hash, so it was not saved.",
    );
  }
  const objectURL = URL.createObjectURL(new Blob([bytes]));
  try {
    downloadDocument(objectURL, filename);
  } finally {
    URL.revokeObjectURL(objectURL);
  }
}

type DocView = "rendered" | "raw";

function FileControls({ paneId }: { paneId: string }) {
  const mobile = useIsMobile();
  const secondary = useWorkspaceStore((s) => s.panes.some((p) => p.id === paneId && p.slot === "secondary"));
  if (mobile || !secondary) return null;
  return <PanelControls closeLabel="Close file" onClose={() => workspaceStore.getState().closePane(paneId)} />;
}

function DocActions({
  copyText,
  truncated,
  reload,
  downloadURL,
  filename,
  view,
  onViewChange,
  remote,
  expectedSha,
  onDownloadError,
}: {
  copyText?: string;
  truncated?: boolean;
  reload: () => void;
  downloadURL: string;
  filename: string;
  view?: DocView;
  onViewChange?: (view: DocView) => void;
  remote: boolean;
  expectedSha?: string;
  onDownloadError?: (message: string | undefined) => void;
}) {
  const downloadHelpId = useId();
  return (
    <div className={CLASS.actions} data-testid="doc-actions">
      {view !== undefined && onViewChange !== undefined && (
        <SegmentedControl<DocView>
          label="Document view"
          hideLabel
          size="sm"
          value={view}
          options={[
            { value: "rendered", label: "Rendered" },
            { value: "raw", label: "Raw" },
          ]}
          onChange={onViewChange}
        />
      )}
      <Button
        variant="quiet"
        size="sm"
        data-testid="doc-download"
        aria-describedby={remote ? downloadHelpId : undefined}
        onClick={() => {
          if (expectedSha === undefined) {
            onDownloadError?.(undefined);
            downloadDocument(downloadURL, filename);
            return;
          }
          void downloadVerifiedDocument(downloadURL, filename, expectedSha)
            .then(() => onDownloadError?.(undefined))
            .catch((error: unknown) => onDownloadError?.(error instanceof Error ? error.message : String(error)));
        }}
      >
        Download
      </Button>
      <Button size="sm" variant="quiet" onClick={reload}>
        Reload
      </Button>
      {copyText !== undefined && <CopyButton text={copyText} label={truncated ? "Copy excerpt" : undefined} />}
      {remote && (
        <span className={CLASS.caption} id={downloadHelpId}>
          On older hubs, update Evener on the session's host to download files.
        </span>
      )}
    </div>
  );
}

type DocFileViewProps = {
  content: DocFileContent;
  reference: FileReference;
  session: string;
  sourcePaneId: string;
  cwd?: string;
  artifactsDir?: string;
  scratchDir?: string;
  reload: () => void;
  downloadURL: string;
  remote: boolean;
  expectedSha?: string;
  onDownloadError?: (message: string | undefined) => void;
};

// Rendered Markdown links resolve against the open document's directory, then
// bind through the served-root rules transcript file links use. The document
// target is decoded filesystem text while an anchor href is URI-encoded, so
// directory segments are encoded before joining the raw href. Local links that
// cannot bind are refused in place; web and custom links keep browser behavior.
const LINK_SCHEME = /^([a-z][a-z\d+.-]*):/i;
const UNSERVED_LINK_NOTICE = "This link points to a file this session can't open.";

function encodeLocalPathSpaces(href: string): string {
  const metadataStart = href.search(/[?#]/u);
  const pathname = metadataStart === -1 ? href : href.slice(0, metadataStart);
  const suffix = metadataStart === -1 ? "" : href.slice(metadataStart);
  return `${pathname.replaceAll(" ", "%20")}${suffix}`;
}

function documentRelativePath(readTarget: string, href: string): string {
  // Keep query and fragment metadata on the joined href for resolveFileLink
  // to validate and strip; only path segments before them resolve against the
  // document directory.
  const encoded = encodeLocalPathSpaces(href);
  const metadataStart = encoded.search(/[?#]/u);
  const pathname = metadataStart === -1 ? encoded : encoded.slice(0, metadataStart);
  const suffix = metadataStart === -1 ? "" : encoded.slice(metadataStart);
  const segments = parentOf(readTarget).split("/").filter(Boolean).map(encodeURIComponent);
  const parts = pathname.split("/");
  for (let index = 0; index < parts.length; index += 1) {
    const segment = parts[index] ?? "";
    const last = index === parts.length - 1;
    if (!last && (segment === "" || segment === ".")) continue;
    if (!last && segment === "..") {
      segments.pop();
      continue;
    }
    segments.push(segment);
  }
  return `/${segments.join("/")}${suffix}`;
}

type DocumentLinkOutcome = { kind: "ignore" } | { kind: "refuse" } | { kind: "open"; reference: FileReference };

function resolveDocumentLink(
  href: string,
  reference: FileReference,
  cwd: string,
  served: ServedRoots,
): DocumentLinkOutcome {
  if (href === "" || href.startsWith("//") || href.startsWith("#") || href.startsWith("?")) return { kind: "ignore" };
  const scheme = LINK_SCHEME.exec(href)?.[1]?.toLowerCase();
  if (scheme !== undefined && scheme !== "file") return { kind: "ignore" };
  if (scheme !== undefined || href.startsWith("/")) {
    const resolved = resolveFileLink(encodeLocalPathSpaces(href), cwd, served);
    return resolved === undefined ? { kind: "refuse" } : { kind: "open", reference: resolved };
  }
  const resolved = resolveFileLink(documentRelativePath(reference.readTarget, href), cwd, served);
  if (resolved === undefined) return { kind: "refuse" };
  if (reference.root === undefined && reference.provenance === "relative" && resolved.root === undefined) {
    const bound = bindFilePath(resolved.path, cwd);
    if (bound !== undefined) return { kind: "open", reference: bound };
  }
  return { kind: "open", reference: resolved };
}

function DocFileView({
  reload,
  content,
  reference,
  session,
  sourcePaneId,
  cwd,
  artifactsDir,
  scratchDir,
  downloadURL,
  remote,
  expectedSha,
  onDownloadError,
}: DocFileViewProps) {
  // Rendered | Raw belongs to a format this pane renders as prose. The mode is
  // local to this document view, so a different file starts rendered while a
  // same-file refresh keeps the reader's choice.
  const [view, setView] = useState<DocView>("rendered");
  const [linkNotice, setLinkNotice] = useState<string | undefined>(undefined);
  const path = reference.path;
  const markdown = !content.binary && isMarkdownPath(path);
  const renderedMarkdown = markdown && view === "rendered";
  const openMarkdownLink = (event: ReactMouseEvent<HTMLDivElement>) => {
    if (
      cwd === undefined ||
      cwd === "" ||
      event.defaultPrevented ||
      event.button !== 0 ||
      event.ctrlKey ||
      event.metaKey ||
      event.shiftKey ||
      event.altKey
    )
      return;
    const anchor = (event.target as Element | null)?.closest?.("a[href]");
    if (!anchor) return;
    const outcome = resolveDocumentLink(anchor.getAttribute("href") ?? "", reference, cwd, {
      artifactsDir,
      scratchDir,
    });
    if (outcome.kind === "ignore") {
      setLinkNotice(undefined);
      return;
    }
    event.preventDefault();
    if (outcome.kind === "refuse") {
      setLinkNotice(UNSERVED_LINK_NOTICE);
      return;
    }
    setLinkNotice(undefined);
    openDocBeside({ session, reference: outcome.reference, sourcePaneId });
  };
  return (
    <>
      <DocActions
        truncated={content.truncated}
        copyText={!content.binary && (!markdown || view === "raw") ? content.text : undefined}
        reload={reload}
        downloadURL={downloadURL}
        filename={filenameOf(path)}
        view={markdown ? view : undefined}
        onViewChange={markdown ? setView : undefined}
        remote={remote}
        expectedSha={expectedSha}
        onDownloadError={onDownloadError}
      />
      {content.truncated && !content.binary && (
        <div className={CLASS.notice} data-testid="doc-truncated-notice">
          <Chip tone="attention">Truncated</Chip>
          <span className={CLASS.caption}>
            {content.totalBytes !== undefined
              ? `Showing the first ${formatDocBytes(DOC_FILE_MAX_BYTES)} of ${formatDocBytes(content.totalBytes)}.`
              : `Showing the first ${formatDocBytes(DOC_FILE_MAX_BYTES)}.`}
          </span>
        </div>
      )}
      {linkNotice !== undefined && (
        <InlineNotice tone="danger" live="alert" data-testid="doc-link-notice">
          {linkNotice}
        </InlineNotice>
      )}
      {content.binary ? (
        <EmptyState
          title="Binary file not shown"
          hint={`${filenameOf(path)} (${formatDocBytes(content.totalBytes ?? content.sizeBytes)})`}
        />
      ) : renderedMarkdown ? (
        <>
          {/* biome-ignore lint/a11y/noStaticElementInteractions: delegates clicks from the rendered Markdown anchors to the document opener */}
          {/* biome-ignore lint/a11y/useKeyWithClickEvents: rendered Markdown anchors own keyboard activation; their clicks bubble here */}
          <div className={CLASS.markdown} onClick={openMarkdownLink}>
            <Markdown source={content.text} />
          </div>
        </>
      ) : (
        <CodeBlockPre wrap={false} className={styles.source}>
          {content.text}
        </CodeBlockPre>
      )}
    </>
  );
}

function DocImageView({ src, path }: { src: string; path: string }) {
  const [zoomed, setZoomed] = useState(false);
  const name = filenameOf(path);
  return (
    <>
      <ZoomableMedia label="Zoom image" onOpen={() => setZoomed(true)}>
        <img data-testid="doc-image" className={CLASS.image} src={src} alt={name} />
      </ZoomableMedia>
      {zoomed && (
        <Dialog open onClose={() => setZoomed(false)} title={name} size="large">
          <img data-testid="doc-lightbox-img" className={CLASS.lightboxImg} src={src} alt={name} />
        </Dialog>
      )}
    </>
  );
}

function BoundDocument({
  params,
  paneId,
  focused,
  reference,
  reopen,
  visible,
  cwd,
  artifactsDir,
  scratchDir,
}: PaneProps<DocParams> & {
  reference: FileReference;
  reopen: number;
  visible: boolean;
  cwd?: string;
  artifactsDir?: string;
  scratchDir?: string;
}) {
  const read = useDocumentRead(params.session, reference, reopen, visible, browserDocPort, true);
  const [downloadError, setDownloadError] = useState<string | undefined>(undefined);
  const hasContent = read.content !== undefined || read.imageGeneration !== undefined;
  const integrity = read.content?.integrity;
  const integrityNotice = integrity === undefined ? undefined : INTEGRITY_NOTICE[integrity];
  // Cross-host file reads provide a capped preview. The image route delivers
  // its complete bytes. Download always goes through the owning host, which
  // serves the whole file even when only a preview was read here.
  const local = hostIdOf(params.session) === LOCAL_HOST;
  const canShare = hasContent && (local || read.imageGeneration !== undefined);
  const downloadURL = docDownloadURL(browserDocPort.origin, params.session, reference.readTarget, reference.path);
  let body: ReactNode;
  if (params.kind === "image" && read.imageGeneration) {
    body = (
      <>
        <DocActions
          reload={read.reload}
          downloadURL={downloadURL}
          filename={filenameOf(reference.path)}
          remote={!local}
          expectedSha={reference.expectedSha}
          onDownloadError={setDownloadError}
        />
        <DocImageView
          key={JSON.stringify([params.session, reference])}
          path={reference.path}
          src={docImageReadURL(browserDocPort.origin, params.session, reference.readTarget, read.imageGeneration)}
        />
      </>
    );
  } else if (read.content)
    body = (
      <DocFileView
        reload={read.reload}
        content={read.content}
        reference={reference}
        session={params.session}
        sourcePaneId={paneId}
        cwd={cwd}
        artifactsDir={artifactsDir}
        scratchDir={scratchDir}
        downloadURL={downloadURL}
        remote={!local}
        expectedSha={reference.expectedSha}
        onDownloadError={setDownloadError}
      />
    );
  else if (read.errorKind) {
    const copy = ERROR_COPY[read.errorKind];
    body =
      params.kind === "image" ? (
        <EmptyState title="Image not available" hint={read.notice} />
      ) : (
        <EmptyState title={copy.title} hint={copy.hint} />
      );
  } else body = <Skeleton />;
  return (
    <PaneScaffold
      title={filenameOf(reference.path)}
      scaffoldMarker="file-viewer"
      paneId={paneId}
      focused={focused}
      footer={
        canShare && iPhoneHost() ? (
          <Button
            block
            variant="secondary"
            icon={
              <Upload
                className={symbolStyles.symbol}
                size={18}
                strokeWidth={ICON_STROKE}
                nonScalingStroke
                aria-hidden="true"
                focusable="false"
              />
            }
            onClick={() =>
              tellIPhoneHost({
                type: "shareDocument",
                ref: params.session,
                path: reference.readTarget,
                namePath: reference.path,
              })
            }
          >
            Open in…
          </Button>
        ) : undefined
      }
      actions={
        <>
          {!hasContent && (
            <Button size="sm" variant="quiet" onClick={read.reload}>
              Reload
            </Button>
          )}
          <FileControls paneId={paneId} />
        </>
      }
    >
      {hasContent && integrityNotice !== undefined && (
        <InlineNotice tone="danger" live="alert" data-testid="doc-integrity-notice">
          {integrityNotice}
        </InlineNotice>
      )}
      {hasContent && downloadError !== undefined && (
        <InlineNotice tone="danger" live="alert" data-testid="doc-download-error">
          {downloadError}
        </InlineNotice>
      )}
      {hasContent && read.notice && <InlineNotice>Showing the last available copy. {read.notice}</InlineNotice>}
      {body}
    </PaneScaffold>
  );
}

function FileDocPane({ params, paneId, focused }: PaneProps<DocParams>) {
  const visible = usePaneVisible();
  useLayoutEffect(() => {
    if (!visible || !focused || !iPhoneHost()) return;
    tellIPhoneHost({ type: "readingDocument", active: true });
    return () => tellIPhoneHost({ type: "readingDocument", active: false });
  }, [visible, focused]);
  const panes = useWorkspaceStore((state) => state.panes);
  const pane = panes.find((candidate) => candidate.id === paneId);
  const retained = pane && documentPaneState(pane);
  const thread = useThreadsStore((state) => state.threads.get(params.session));
  const cwd = thread?.cwd;
  const artifactsDir = thread?.artifactsDir;
  const scratchDir = thread?.scratchDir;
  // A cached shell or unconfirmed pre-ready cached outline preview (status.type === "")
  // publishes before its authoritative read and carries no artifacts/scratch root yet.
  // A missing root proves nothing until that read lands, so the pane stays pending
  // rather than declaring the file gone.
  const shellOnly =
    useThreadsStore((state) => state.cacheLifetimes.get(params.session)?.shell === true) || thread?.status.type === "";

  useThreadClaim(params.session);

  let reference: FileReference | undefined;
  if (retained?.reference) {
    if (cwd && cwd !== retained.reference.cwd) reference = rebindFileReference(retained.reference, cwd);
    else reference = retained.reference;
  } else if (params.root === "artifacts") {
    // A restored artifacts document: bind the concrete target this pane
    // opened, not the filename, so a stable ref that now names a replacement
    // session cannot substitute a different file of the same name.
    reference =
      artifactsDir === undefined || params.artifactTarget === undefined
        ? undefined
        : bindArtifactPath(params.artifactTarget, artifactsDir);
  } else if (params.root === "scratch") {
    // A restored scratch document binds its recorded target the same way, so
    // a replacement session's scratch cannot substitute a different file of
    // the same name.
    reference =
      scratchDir === undefined || params.scratchTarget === undefined
        ? undefined
        : bindScratchPath(params.scratchTarget, scratchDir);
  } else if (params.root === "attached") {
    // A restored upload binds its own absolute stage target, which no session
    // root advertises; it never depends on the working or scratch directory.
    reference =
      params.attachedTarget === undefined
        ? undefined
        : bindAttachedFilePath(params.attachedTarget, params.path, {
            forceFile: params.forceFile,
            expectedSha: params.expectedSha,
          });
  } else if (cwd) reference = bindFilePath(params.path, cwd);
  useLayoutEffect(() => {
    if (!pane || !reference || retained?.reference === reference) return;
    recordDocumentPaneState(pane, { reference, origin: retained?.origin, reopen: retained?.reopen ?? 0 });
  }, [pane, reference, retained]);

  // A restored retained-root document (artifacts, scratch) whose recorded
  // target the loaded snapshot rejects (Clear moved the ref to another
  // session) is unavailable for good, not still loading: the snapshot has
  // arrived and does not contain it. A snapshot that advertises no such root
  // at all counts the same way, which is a supported answer rather than a
  // missing field.
  // Only retained-root documents can be rejected by a replacement snapshot:
  // an attached upload's target is outside every served root, so the absence of
  // a scratch directory says nothing about it.
  const targetRejected =
    !retained?.reference &&
    !shellOnly &&
    // An attached upload names its own absolute target; a missing or invalid
    // one can never bind, so it is unavailable now, not still loading.
    ((params.root === "attached" && !reference) ||
      (thread !== undefined &&
        ((params.root === "artifacts" && params.artifactTarget !== undefined) ||
          (params.root === "scratch" && params.scratchTarget !== undefined))));
  if (targetRejected && !reference)
    return (
      <PaneScaffold
        scaffoldMarker="file-viewer"
        actions={<FileControls paneId={paneId} />}
        title={filenameOf(params.path)}
        paneId={paneId}
        focused={focused}
      >
        <EmptyState
          title="File not available"
          hint="This report belonged to an earlier session and is not in this one."
          reason="unavailable"
        />
      </PaneScaffold>
    );
  if (!reference)
    return (
      <PaneScaffold
        scaffoldMarker="file-viewer"
        actions={<FileControls paneId={paneId} />}
        title={filenameOf(params.path)}
        paneId={paneId}
        focused={focused}
      >
        {thread?.status.type === "" && thread.history?.failed !== undefined ? (
          <EmptyState
            title="Session metadata unavailable"
            hint="Could not load session metadata for this file."
            reason="unavailable"
          />
        ) : (
          <Skeleton />
        )}
      </PaneScaffold>
    );
  return (
    <BoundDocument
      params={params}
      paneId={paneId}
      focused={focused}
      reference={reference}
      reopen={retained?.reopen ?? 0}
      visible={visible}
      cwd={cwd}
      artifactsDir={artifactsDir}
      scratchDir={scratchDir}
    />
  );
}

export default function DocPane(props: PaneProps<DocPaneParams>) {
  if (props.params.kind === "snapshot") {
    return (
      <SnapshotPane
        params={props.params}
        paneId={props.paneId}
        focused={props.focused}
        actions={<FileControls paneId={props.paneId} />}
      />
    );
  }
  return <FileDocPane params={props.params} paneId={props.paneId} focused={props.focused} />;
}
