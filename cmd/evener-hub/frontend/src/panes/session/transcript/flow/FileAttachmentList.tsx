// The transcript's attached-file row: the files a user attached to a turn
// (wire ItemFile), rendered beside the message text and image gallery.
//
// A delivered item carries the staged absolute path of each file. Clicking it
// opens the document pane at that exact target through `openDocBeside`: the
// upload lives outside every served root, so its reference is bound by
// `bindAttachedFilePath` rather than against the working directory. A file over
// the inline image cap is forced to the file representation, because the image
// route would hand the pane more bytes than it should decode inline.
//
// A provisional row, or a pending projection that names no staged path, carries
// only the name and size it was composed with. Those render as an inert Chip
// marker: there is nothing on disk to open yet, so an inert label is the
// honest affordance.
//
// An inherited row (authorship.inherited) is one a fork copied from an
// ancestor session, and the fork copies the row, not the upload: `path` still
// names the ancestor's scratch, which this session's session-scoped doc read
// cannot serve. Those render as the same inert marker rather than a control
// that opens a document the hub will refuse.

import { fileExtensionLabel, formatBytes, type ItemFile, MAX_IMAGE_BYTES } from "@evener/appwire-client";
import { bindAttachedFilePath } from "@evener/appwire-client/docContent";
import { useTranscriptRenderContext } from "../../../../transcriptDisplay/renderContext";
import { Button, Chip } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { openDocBeside } from "../../../doc/openDoc";
import styles from "./FileAttachmentList.module.css";

export interface FileAttachmentListProps {
  files: readonly ItemFile[] | undefined;
  /** The transcript's session; the render context supplies the source pane. */
  sessionRef?: string;
  /** The row was copied from an ancestor session, so its staged path is in
   * that session's scratch. */
  inherited?: boolean;
}

const CLASS = {
  list: requireClass(styles.list, "FileAttachmentList.module.css", "list"),
  item: requireClass(styles.item, "FileAttachmentList.module.css", "item"),
  ext: requireClass(styles.ext, "FileAttachmentList.module.css", "ext"),
  name: requireClass(styles.name, "FileAttachmentList.module.css", "name"),
  size: requireClass(styles.size, "FileAttachmentList.module.css", "size"),
};

function FileLabel({ file }: { file: ItemFile }) {
  const extension = fileExtensionLabel(file.name);
  // A pathless row is pending, and a pending projection can name no size: its
  // display type floors that absence at zero, so state none rather than claim
  // 0 B for a file that still has bytes.
  const hasKnownSize = file.path !== undefined || file.size > 0;
  return (
    <>
      {extension !== undefined && <span className={CLASS.ext}>{extension}</span>}
      <span className={CLASS.name}>{file.name}</span>
      {hasKnownSize && <span className={CLASS.size}>{formatBytes(file.size)}</span>}
    </>
  );
}

export function FileAttachmentList({ files, sessionRef, inherited }: FileAttachmentListProps) {
  const { thread: renderThread, sourcePaneId } = useTranscriptRenderContext();
  if (files === undefined || files.length === 0) return null;
  const session = sessionRef ?? renderThread?.ref;
  const canOpen = !inherited && session !== undefined && sourcePaneId !== undefined;

  function open(file: ItemFile) {
    if (session === undefined || sourcePaneId === undefined || file.path === undefined) return;
    const reference = bindAttachedFilePath(file.path, file.name, {
      forceFile: file.size > MAX_IMAGE_BYTES,
      ...(file.sha === undefined ? {} : { expectedSha: file.sha }),
    });
    if (reference === undefined) return;
    openDocBeside({ session, reference, sourcePaneId });
  }

  return (
    <ul className={CLASS.list}>
      {files.map((file, index) => (
        <li
          // biome-ignore lint/suspicious/noArrayIndexKey: the wire carries no stable per-file id; the row is a display list
          key={`${file.name}:${file.path ?? "pending"}:${index}`}
          className={CLASS.item}
        >
          {canOpen && file.path !== undefined ? (
            <Button variant="secondary" size="sm" data-testid="file-attachment-button" onClick={() => open(file)}>
              <FileLabel file={file} />
            </Button>
          ) : (
            <Chip
              tone="neutral"
              variant="solid"
              kind={inherited ? "inherited" : undefined}
              title={inherited ? "Attached in the session this one was forked from" : undefined}
              data-testid="file-attachment-chip"
            >
              <FileLabel file={file} />
            </Chip>
          )}
        </li>
      ))}
    </ul>
  );
}
