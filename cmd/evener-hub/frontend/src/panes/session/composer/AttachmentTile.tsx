// AttachmentTile: one staged attachment, from the moment it is pasted to the
// moment it is sent.
//
// TWO SURFACES, ONE TILE (kata kbg7). The session composer and the spawn
// pane both stage images through attachments/useAttachments, so both render
// this - staging an image is one act and looks like one thing either way.
// It stays here, next to the pipeline it draws, rather than moving to
// widgets/: it is typed on PendingAttachment, a composer-domain shape, and a
// widget that imported a pane's type would point the dependency backwards.
// panes/spawn already reaches into this directory for AttachIcon, the
// clipboard reader and the hook itself; this is the fourth of the same kind.
//
// ONE SHAPE FOR BOTH STATES (kata 39xe). A staged attachment is a tile
// whether or not its PNG re-encode has landed: an empty slot while it is
// encoding, the decoded thumbnail once it settles. That is a visual call
// (Jesse, 2026-07-30) and it is also what makes the remove button safe.
// Pending used to render a text <Chip> and settled a raw <div> at the same
// list position; React reconciles by element TYPE at a position, so it
// unmounted the chip's remove button rather than updating it, and a user
// holding tab-focus on that button when the decode landed had focus fall to
// <body> - reproduced, and pinned by Composer.test.tsx's own regression
// test. Here the outer element and the remove button never change type or
// position, so React updates them across the transition and focus stays put.
// Keep it that way: any future state must vary what FILLS the tile, never
// what the tile or its controls ARE.
//
// EVERY ITEM IS AN IMAGE, so there is exactly one branch and no
// "attachment that isn't an image" fallback to drift out of sync with this
// one. Both doors enforce it: the package's attachmentLimits rejectionReason
// refuses any file whose type is not image/*, and recovery/recoveryDraft.ts
// only lifts input items of type "image" out of a recovered mutation.
import { useState } from "react";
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
};

export function AttachmentTile({ item, onRemove }: AttachmentTileProps) {
  const [lightboxOpen, setLightboxOpen] = useState(false);
  // `data` is the one thing that decides whether there is a picture to draw.
  // A recovered attachment (recovery/recoveryDraft.ts) arrives with data and
  // pending:false but no dimensions, so `pending` and "has dimensions" are
  // both the wrong question here - and each answers its own smaller one
  // below.
  const source = item.data === undefined ? undefined : `data:${item.mediaType};base64,${item.data}`;

  return (
    <>
      {/* data-testid, not the CSS-module class, is what the browser guards
          select on (scripts/spawnguard): a hashed module class is a build
          detail, and a guard that measures the real tree needs a selector the
          component owns. */}
      <ImageThumbnail
        frameClassName={CLASS.imageTile}
        frameTestId="attachment-tile"
        src={source}
        // Decorative: the trigger's label already carries the name, and a
        // second announcement of the same filename is just noise.
        alt=""
        label={`View ${item.name}`}
        onOpen={() => setLightboxOpen(true)}
        imageClassName={CLASS.imageThumbnail}
        // The tile is a fixed 80x80 box (.imageTile in composer.module.css).
        // A fixed size keeps this base64 payload out of the shared intrinsic
        // dimension cache, which is keyed by src.
        width={80}
        height={80}
        radius="inherit"
        placeholder={
          source === undefined ? (
            // Named, so a screen reader hears which attachment is holding
            // things up. Not a live region: eight of those announcing at once
            // is noise, and the state resolves on its own in a few frames.
            <div className={CLASS.imagePending} role="img" aria-label={`${item.name} (still processing)`} />
          ) : undefined
        }
        // Last, always, in both states - see this file's header comment.
        overlay={
          <>
            {item.width !== undefined && item.height !== undefined && (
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
      {source !== undefined && lightboxOpen && (
        <MediaLightbox open onClose={() => setLightboxOpen(false)} title={item.name} src={source} alt={item.name} />
      )}
    </>
  );
}
