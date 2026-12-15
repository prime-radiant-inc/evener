// ImageGallery: thumbnails for a set of images, each already carrying a
// resolved src plus whatever name/path/source the wire attached (see this
// module's own report for the adoption line messages/tools import to
// actually render item.images/item.outputImages through this), with a
// shared Dialog-based lightbox (prev/next - by click, or the Left/Right
// arrow keys, kata b4xf - wraps at the ends, Esc/backdrop-close via Dialog's
// own contract, size="large" so it fills almost the whole viewport rather
// than Dialog's default compact width). ItemModel.images/outputImages are
// already display-ready ItemImage objects by the time they reach here
// (reducer.ts's imagesToItemImages/outputImagesToItemImages resolve the
// wire's InputItem/OutputImage objects to one src each, preferring the
// sha-addressed `/s/{ref}/images/{sha}` route - cmd/evener-hub/
// web_workspace.go, handleSessionImage - while keeping name/path/source
// alongside instead of discarding them, kata byq2) - this component does no
// URL construction of its own, only rendering src and a caption built from
// whichever of those three survives (captionFor, below).
//
// "Adjacent" (kata b4xf's arrow-key ask) means the other images passed in
// the SAME `images` prop - i.e. the same tool call's outputImages
// (ToolCallItem.tsx) or the same user message's images (UserMessageItem.tsx)
// - never images from a different item elsewhere in the transcript. That's
// already how the Previous/Next buttons group images; the arrow keys use the
// exact same step() below, not a new grouping.

import type { ItemImage } from "@evener/appwire-client";
import { type ComponentProps, useCallback, useEffect, useState } from "react";
import { useProtectedImage } from "../../../../authImage";
import { Button, ImageThumbnail, MediaLightbox } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import styles from "./imagegallery.module.css";

export interface ImageGalleryProps {
  images: ItemImage[] | undefined;
  // Undefined: the default 96px cover-crop thumbnails. "large": each image
  // whole at up to 600px square (aspect preserved) - the one caller today
  // is read_file's image read (toolRenderers.ts's outputImageSize). The
  // click-to-open lightbox is the same in both sizes.
  size?: "large";
}

const CLASS = {
  strip: requireClass(styles.strip, "imagegallery.module.css", "strip"),
  thumb: requireClass(styles.thumb, "imagegallery.module.css", "thumb"),
  thumbLarge: requireClass(styles.thumbLarge, "imagegallery.module.css", "thumbLarge"),
  thumbImg: requireClass(styles.thumbImg, "imagegallery.module.css", "thumbImg"),
  thumbImgLarge: requireClass(styles.thumbImgLarge, "imagegallery.module.css", "thumbImgLarge"),
  caption: requireClass(styles.caption, "imagegallery.module.css", "caption"),
  nav: requireClass(styles.nav, "imagegallery.module.css", "nav"),
};

function altFor(index: number, total: number): string {
  return `Image ${index + 1} of ${total}`;
}

// The one label left once url/path/name have already been spent resolving
// src (see this file's top comment): name is the most recognizable to a
// reader, path the next most, source - an OutputImage-only, coarse
// provenance tag ("written-file", "read-file", "shell-path", "tool-result") -
// the last resort rather than no caption at all. Mockup 20 held a caption
// constant across all four multi-image alternatives it explored; undefined
// here means none of the three survived, so the caller renders no caption
// line at all.
function captionFor(image: ItemImage): string | undefined {
  return image.name ?? image.path ?? image.source;
}

type AuthedThumbnailProps = {
  image: ItemImage;
  onImageError: () => void;
} & Omit<ComponentProps<typeof ImageThumbnail>, "src" | "onImageError">;
function AuthedThumbnail({ image, onImageError, ...props }: AuthedThumbnailProps) {
  const src = useProtectedImage(image.src);
  useEffect(() => {
    if (src === null) onImageError();
  }, [src, onImageError]);
  if (src == null) return null;
  return <ImageThumbnail {...props} src={src} onImageError={onImageError} />;
}

const PENDING_IMAGE = "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==";

type AuthedLightboxProps = { src: string } & Omit<ComponentProps<typeof MediaLightbox>, "src">;
function AuthedLightbox({ src, ...props }: AuthedLightboxProps) {
  const resolved = useProtectedImage(src);
  return <MediaLightbox {...props} src={resolved ?? PENDING_IMAGE} />;
}

export function ImageGallery({ images: supplied, size }: ImageGalleryProps) {
  // null = closed; a number is the open lightbox's current index.
  const [openIndex, setOpenIndex] = useState<number | null>(null);
  // A src the browser refused to load. A descriptor names bytes some server
  // said it can serve, and it can still be wrong about that - the file-backed
  // /doc/image route re-reads a path the tool named, which the session may
  // since have moved or deleted - and a broken-image glyph is a worse answer
  // than no thumbnail. Dropping the image on error leaves the row looking
  // exactly as it would have with no descriptor at all. This is deliberately
  // NOT the mechanism that covers a descriptor arriving before its bytes are
  // fetchable: the daemon holds such a descriptor until its round is written
  // (kata v3dv), because a src dropped here never gets a second attempt in
  // this view.
  const [unloadable, setUnloadable] = useState<ReadonlySet<string>>(() => new Set());
  const markUnloadable = useCallback((src: string) => {
    setUnloadable((current) => (current.has(src) ? current : new Set(current).add(src)));
  }, []);
  const images = supplied?.filter((image) => !unloadable.has(image.src));
  // Computed before the `images` early return below, and hooks ordered
  // ahead of it too (Rules of Hooks: every hook here must run on every
  // render, regardless of whether this instance ends up rendering nothing).
  const total = images?.length ?? 0;
  const isOpen = openIndex !== null;

  const step = useCallback(
    (delta: number) => {
      setOpenIndex((current) => (current === null ? current : (current + delta + total) % total));
    },
    [total],
  );

  // Left/Right arrow-key navigation while the lightbox is open (kata b4xf),
  // gated on the same total>1 the Previous/Next buttons use below - with
  // only one image there's nothing to step to, so no listener is attached
  // at all. A window listener, not a handler on some element inside the
  // dialog: initial focus can land on Dialog's own close button
  // (OverlayPanel.tsx), which sits outside this component's own subtree, so
  // a listener scoped to an element in here could miss it. Always removed
  // on close (isOpen flips false) or unmount, so a closed gallery's
  // keydowns never leak into whatever opens next.
  useEffect(() => {
    if (!isOpen || total <= 1) return;
    function handleKeyDown(event: KeyboardEvent) {
      if (event.key === "ArrowLeft") step(-1);
      else if (event.key === "ArrowRight") step(1);
    }
    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  }, [isOpen, total, step]);

  if (!images || images.length === 0) return null;
  // noUncheckedIndexedAccess means images[openIndex] is ItemImage|undefined
  // even though openIndex (set only via a valid map index, or step()'s own
  // modulo) is always in range - activeImage narrows that once, for both the
  // lightbox img and its caption below.
  const activeImage = openIndex !== null ? images[openIndex] : undefined;
  const activeCaption = activeImage !== undefined ? captionFor(activeImage) : undefined;

  return (
    <div className={CLASS.strip}>
      {images.map((image, i) => {
        const caption = captionFor(image);
        return (
          // image.src is a content-addressed URL (/s/{ref}/images/{sha}, see
          // this file's own top comment) - already unique per distinct image
          // on its own; +i here is belt-and-suspenders against a literal
          // duplicate (two entries hashing the same, which would collide as
          // a bare-src key), not standing in for a missing real id.
          <AuthedThumbnail
            // biome-ignore lint/suspicious/noArrayIndexKey: src is already content-stable, see above
            key={image.src + i}
            image={image}
            alt={altFor(i, total)}
            // No label: the thumbnail's alt text and caption name it.
            onOpen={() => setOpenIndex(i)}
            frameClassName={size === "large" ? `${CLASS.thumb} ${CLASS.thumbLarge}` : CLASS.thumb}
            imageClassName={size === "large" ? `${CLASS.thumbImg} ${CLASS.thumbImgLarge}` : CLASS.thumbImg}
            caption={caption}
            captionClassName={CLASS.caption}
            captionTestId="image-gallery-caption"
            triggerTestId="image-gallery-thumb"
            // Decode-scheduling only: thumbnails below the fold must not force
            // the browser to fetch/decode full bytes up front. Opening the
            // lightbox is an explicit request for the full image, so its
            // image stays eager.
            loading="lazy"
            decoding="async"
            // Reserve the 96px box before CSS/decode so lazy thumbnails don't
            // shift layout on load. Only the default cover-crop thumbnails
            // have a fixed box - size="large" preserves each image's own
            // aspect ratio (unknown up front), so no attrs there.
            width={size === "large" ? undefined : 96}
            height={size === "large" ? undefined : 96}
            onImageError={() => markUnloadable(image.src)}
          />
        );
      })}

      {openIndex !== null && activeImage !== undefined && (
        <AuthedLightbox
          key={activeImage.src}
          open
          onClose={() => setOpenIndex(null)}
          title={altFor(openIndex, total)}
          src={activeImage.src}
          alt={altFor(openIndex, total)}
          caption={activeCaption}
          captionTestId="image-gallery-lightbox-caption"
          imageTestId="image-gallery-lightbox-img"
        >
          {total > 1 && (
            <div className={CLASS.nav}>
              <Button variant="quiet" size="sm" data-testid="image-gallery-prev" onClick={() => step(-1)}>
                Previous
              </Button>
              <Button variant="quiet" size="sm" data-testid="image-gallery-next" onClick={() => step(1)}>
                Next
              </Button>
            </div>
          )}
        </AuthedLightbox>
      )}
    </div>
  );
}
