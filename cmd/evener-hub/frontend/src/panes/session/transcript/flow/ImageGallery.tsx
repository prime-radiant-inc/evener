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

import { ImageRetry, type ItemImage } from "@evener/appwire-client";
import { useCallback, useEffect, useMemo, useState, useSyncExternalStore } from "react";
import { connectionStore, useConnectionStore } from "../../../../stores/connection";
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
  missing: requireClass(styles.missing, "imagegallery.module.css", "missing"),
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

interface GalleryThumbnailProps {
  image: ItemImage;
  alt: string;
  large: boolean;
  onOpen(): void;
  onMissing(src: string, missing: boolean): void;
}

// One image of the strip. A descriptor names bytes some server said it can
// serve, and a load can still fail: the connection drops, or the file-backed
// /doc/image route re-reads a path the session has since moved or deleted.
// ImageRetry asks again; between loads the frame stays empty rather than
// showing the browser's broken-image glyph, and a picture that never loads
// says so.
function GalleryThumbnail({ image, alt, large, onOpen, onMissing }: GalleryThumbnailProps) {
  const { src } = image;
  const connected = useConnectionStore((connection) => connection.state === "ready");
  const retry = useMemo(() => new ImageRetry(src, connectionStore.getState().state === "ready"), [src]);
  const { phase, attempt } = useSyncExternalStore(retry.subscribe, retry.getState);
  useEffect(() => retry.setConnected(connected), [retry, connected]);
  const missing = phase !== "requested";
  useEffect(() => onMissing(src, missing), [onMissing, src, missing]);
  const caption = captionFor(image);
  return (
    <ImageThumbnail
      key={attempt}
      src={src}
      alt={alt}
      // No label: the thumbnail's alt text and caption name it.
      onOpen={onOpen}
      frameClassName={large ? `${CLASS.thumb} ${CLASS.thumbLarge}` : CLASS.thumb}
      imageClassName={large ? `${CLASS.thumbImg} ${CLASS.thumbImgLarge}` : CLASS.thumbImg}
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
      width={large ? undefined : 96}
      height={large ? undefined : 96}
      onImageError={() => retry.failed()}
      placeholder={
        missing ? (
          <>
            {phase === "unavailable" ? (
              <div className={CLASS.missing} data-testid="image-gallery-unavailable">
                Image unavailable
              </div>
            ) : (
              <div className={CLASS.missing} role="img" aria-label={alt} data-testid="image-gallery-waiting" />
            )}
            {caption !== undefined && (
              <span className={CLASS.caption} data-testid="image-gallery-caption">
                {caption}
              </span>
            )}
          </>
        ) : undefined
      }
    />
  );
}

export function ImageGallery({ images, size }: ImageGalleryProps) {
  // null = closed; a number is the open lightbox's current index.
  const [openIndex, setOpenIndex] = useState<number | null>(null);
  // The srcs with no picture to show right now. The lightbox steps past them.
  const [missing, setMissing] = useState<ReadonlySet<string>>(() => new Set());
  const markMissing = useCallback((src: string, isMissing: boolean) => {
    setMissing((current) => {
      if (current.has(src) === isMissing) return current;
      const next = new Set(current);
      if (isMissing) next.add(src);
      else next.delete(src);
      return next;
    });
  }, []);
  // Hooks sit ahead of the `images` early return below (Rules of Hooks: every
  // hook here must run on every render, regardless of whether this instance
  // ends up rendering nothing).
  const total = images?.length ?? 0;
  const isOpen = openIndex !== null;
  const canStep = images !== undefined && images.filter((image) => !missing.has(image.src)).length > 1;

  const step = useCallback(
    (delta: 1 | -1) => {
      setOpenIndex((current) => {
        if (current === null || !images) return current;
        let next = current;
        do next = (next + delta + images.length) % images.length;
        while (next !== current && missing.has(images[next]?.src ?? ""));
        return next;
      });
    },
    [images, missing],
  );

  // Left/Right arrow-key navigation while the lightbox is open (kata b4xf),
  // gated on the same canStep the Previous/Next buttons use below - with
  // only one image there's nothing to step to, so no listener is attached
  // at all. A window listener, not a handler on some element inside the
  // dialog: initial focus can land on Dialog's own close button
  // (OverlayPanel.tsx), which sits outside this component's own subtree, so
  // a listener scoped to an element in here could miss it. Always removed
  // on close (isOpen flips false) or unmount, so a closed gallery's
  // keydowns never leak into whatever opens next.
  useEffect(() => {
    if (!isOpen || !canStep) return;
    function handleKeyDown(event: KeyboardEvent) {
      if (event.key === "ArrowLeft") step(-1);
      else if (event.key === "ArrowRight") step(1);
    }
    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  }, [isOpen, canStep, step]);

  if (!images || images.length === 0) return null;
  // noUncheckedIndexedAccess means images[openIndex] is ItemImage|undefined
  // even though openIndex (set only via a valid map index, or step()'s own
  // modulo) is always in range - activeImage narrows that once, for both the
  // lightbox img and its caption below.
  const activeImage = openIndex !== null ? images[openIndex] : undefined;
  const activeCaption = activeImage !== undefined ? captionFor(activeImage) : undefined;

  return (
    <div className={CLASS.strip}>
      {images.map((image, i) => (
        // image.src is a content-addressed URL (/s/{ref}/images/{sha}, see
        // this file's own top comment) - already unique per distinct image
        // on its own; +i here is belt-and-suspenders against a literal
        // duplicate (two entries hashing the same, which would collide as
        // a bare-src key), not standing in for a missing real id.
        <GalleryThumbnail
          // biome-ignore lint/suspicious/noArrayIndexKey: src is already content-stable, see above
          key={image.src + i}
          image={image}
          alt={altFor(i, total)}
          large={size === "large"}
          onOpen={() => setOpenIndex(i)}
          onMissing={markMissing}
        />
      ))}

      {openIndex !== null && activeImage !== undefined && (
        <MediaLightbox
          open
          onClose={() => setOpenIndex(null)}
          title={altFor(openIndex, total)}
          src={activeImage.src}
          alt={altFor(openIndex, total)}
          caption={activeCaption}
          captionTestId="image-gallery-lightbox-caption"
          imageTestId="image-gallery-lightbox-img"
        >
          {canStep && (
            <div className={CLASS.nav}>
              <Button variant="quiet" size="sm" data-testid="image-gallery-prev" onClick={() => step(-1)}>
                Previous
              </Button>
              <Button variant="quiet" size="sm" data-testid="image-gallery-next" onClick={() => step(1)}>
                Next
              </Button>
            </div>
          )}
        </MediaLightbox>
      )}
    </div>
  );
}
