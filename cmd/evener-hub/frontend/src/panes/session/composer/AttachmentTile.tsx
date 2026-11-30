// AttachmentTile: one staged attachment, from the moment it is picked to the
// moment it is sent.
//
// TWO SURFACES, ONE TILE (kata kbg7). The session composer and the spawn
// pane both stage attachments through attachments/useAttachments, so both
// render this - staging an attachment is one act and looks like one thing
// either way. It stays here, next to the pipeline it draws, rather than moving
// to widgets/: it is typed on PendingAttachment, a composer-domain shape, and
// a widget that imported a pane's type would point the dependency backwards.
//
// ONE SHAPE FOR EVERY STATE (kata 39xe). A staged attachment is a tile whether
// it is still being prepared, a settled image, or an ordinary file: an empty
// slot while it is processing, the decoded thumbnail once it settles, or the
// file's own name and size. That is a visual call (Jesse, 2026-07-30) and it
// is also what makes the remove button safe. Pending used to render a text
// <Chip> and settled a raw <div> at the same list position; React reconciles
// by element TYPE at a position, so it unmounted the chip's remove button
// rather than updating it, and a user holding tab-focus on that button when
// the decode landed had focus fall to <body> - reproduced, and pinned by
// Composer.test.tsx's own regression test. Here the outer element and the
// remove button never change type or position, so React updates them across
// the transition and focus stays put. The same holds for the image-to-file
// fallback: only what fills the frame changes. Keep it that way: any future
// state must vary what FILLS the tile, never what the tile or its controls ARE.

import { fileExtensionLabel, formatBytes } from "@evener/appwire-client";
import { type ReactNode, useEffect, useState } from "react";
import { CloseIcon, IconButton, ImageThumbnail, MediaLightbox } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import type { PendingAttachment } from "./attachments/useAttachments";
import styles from "./composer.module.css";

export interface AttachmentTileProps {
  item: PendingAttachment;
  onRemove: () => void;
}

const CLASS = {
  imageTile: requireClass(styles.imageTile, "composer.module.css", "imageTile"),
  imagePending: requireClass(styles.imagePending, "composer.module.css", "imagePending"),
  imageThumbnail: requireClass(styles.imageThumbnail, "composer.module.css", "imageThumbnail"),
  dimensionsOverlay: requireClass(styles.dimensionsOverlay, "composer.module.css", "dimensionsOverlay"),
  removeSlot: requireClass(styles.removeSlot, "composer.module.css", "removeSlot"),
  fileTileBody: requireClass(styles.fileTileBody, "composer.module.css", "fileTileBody"),
  fileExt: requireClass(styles.fileExt, "composer.module.css", "fileExt"),
  fileName: requireClass(styles.fileName, "composer.module.css", "fileName"),
  fileSize: requireClass(styles.fileSize, "composer.module.css", "fileSize"),
  filePending: requireClass(styles.filePending, "composer.module.css", "filePending"),
};

const FILE_EXTENSION_MAX_LENGTH = 4;

export function AttachmentTile({ item, onRemove }: AttachmentTileProps) {
  const [lightboxOpen, setLightboxOpen] = useState(false);
  const [blobUrl, setBlobUrl] = useState<string>();
  const isFile = item.kind === "file";

  // The encoded bytes settle into a Blob, not into a base64 string. One object
  // URL owns that Blob for as long as the tile (or those bytes) exists: revoke
  // it on blob change and on unmount so a removed attachment does not leak.
  // Legacy recovered records still carry inline base64 and skip this entirely.
  useEffect(() => {
    if (isFile || item.blob === undefined) {
      setBlobUrl(undefined);
      return;
    }
    const url = URL.createObjectURL(item.blob);
    setBlobUrl(url);
    return () => URL.revokeObjectURL(url);
  }, [isFile, item.blob]);

  const source = item.data === undefined ? blobUrl : `data:${item.mediaType};base64,${item.data}`;

  let placeholder: ReactNode;
  if (isFile) {
    placeholder = (
      <div className={CLASS.fileTileBody} data-testid="attachment-file">
        <span className={CLASS.fileExt}>{fileExtensionLabel(item.name, FILE_EXTENSION_MAX_LENGTH) ?? "FILE"}</span>
        <span className={CLASS.fileName} title={item.name}>
          {item.name}
        </span>
        {item.size !== undefined && <span className={CLASS.fileSize}>{formatBytes(item.size)}</span>}
        {item.pending && <span className={CLASS.filePending} aria-hidden="true" />}
      </div>
    );
  } else if (source === undefined) {
    // Named, so a screen reader hears which attachment is holding things up.
    // Not a live region: eight of those announcing at once is noise, and the
    // state resolves on its own in a few frames.
    placeholder = <div className={CLASS.imagePending} role="img" aria-label={`${item.name} (still processing)`} />;
  }

  return (
    <>
      {/* data-testid, not the CSS-module class, is what the browser guards
          select on (scripts/spawnguard): a hashed module class is a build
          detail, and a guard that measures the real tree needs a selector the
          component owns. */}
      <ImageThumbnail
        frameClassName={CLASS.imageTile}
        frameTestId="attachment-tile"
        src={isFile ? undefined : source}
        // Decorative: the trigger's label already carries the name, and a
        // second announcement of the same filename is just noise.
        alt=""
        label={`View ${item.name}`}
        onOpen={isFile ? undefined : () => setLightboxOpen(true)}
        imageClassName={CLASS.imageThumbnail}
        // The tile is a fixed 80x80 box (.imageTile in composer.module.css).
        // A fixed size keeps this base64 payload out of the shared intrinsic
        // dimension cache, which is keyed by src.
        width={80}
        height={80}
        radius="inherit"
        placeholder={placeholder}
        // Last, always, in every state - see this file's header comment.
        overlay={
          <>
            {!isFile && item.width !== undefined && item.height !== undefined && (
              <div className={CLASS.dimensionsOverlay}>
                {item.width}×{item.height}
              </div>
            )}
            <span className={CLASS.removeSlot}>
              <IconButton
                label={`Remove ${item.name}`}
                icon={<CloseIcon size={10} />}
                variant="secondary"
                size="sm"
                onClick={onRemove}
              />
            </span>
          </>
        }
      />
      {!isFile && source !== undefined && lightboxOpen && (
        <MediaLightbox open onClose={() => setLightboxOpen(false)} title={item.name} src={source} alt={item.name} />
      )}
    </>
  );
}
