import { type ReactNode, useLayoutEffect, useRef, useState } from "react";
import { createRecencyMap } from "../../recencyMap";
import { ZoomableMedia } from "../zoomablemedia";

/** The dimensions one decoded image reported, so a remount can reserve the box
 * it last occupied before the new decode lands. */
interface CachedImageDimensions {
  naturalWidth: number;
  naturalHeight: number;
  renderedWidth: number;
}

const IMAGE_SIZE_CACHE_LIMIT = 256;
// Module-scoped so it survives the unmount a virtualized transcript causes.
// Insertion order is recency: a hit or a load moves an entry to the end.
const imageDimensionsBySrc = createRecencyMap<CachedImageDimensions>({ maxEntries: IMAGE_SIZE_CACHE_LIMIT });

function rememberImageDimensions(src: string, dimensions: CachedImageDimensions): void {
  imageDimensionsBySrc.set(src, dimensions);
}

function cachedImageDimensions(src: string): CachedImageDimensions | undefined {
  return imageDimensionsBySrc.get(src);
}

/** Test-only: a fresh cache between cases. */
export function resetImageThumbnailSizeCacheForTests(): void {
  imageDimensionsBySrc.clear();
}

export interface ImageThumbnailProps {
  /** The image to draw. Omit only while the media is not ready, passing
   * `placeholder` instead so the frame and its overlay keep their positions. */
  src?: string;
  /** The image's text alternative. Decorative when the trigger's label or a
   * caption already names it. */
  alt?: string;
  /** Opens the larger view. The caller owns the lightbox (pair it with
   * MediaLightbox). */
  onOpen?: () => void;
  /** The trigger's accessible name. Omit when the image's alt text and any
   * caption already name what opens. */
  label?: string;
  /** The frame element's class: the caller's size, background, overflow, and
   * hover skin, composed with the shared edge/radius frame. */
  frameClassName?: string;
  /** The image's class: the caller's rendered size and fit. */
  imageClassName?: string;
  /** A text-alternative caption drawn inside the trigger. */
  caption?: ReactNode;
  captionClassName?: string;
  captionTestId?: string;
  /** Intrinsic box attributes for a thumbnail that reserves its box before
   * decode. Omit both to let the image keep its own aspect ratio. */
  width?: number;
  height?: number;
  loading?: "lazy" | "eager";
  decoding?: "async" | "sync" | "auto";
  /** A source the browser could not load, so the caller can drop it. */
  onImageError?: () => void;
  /** Content drawn in the frame after the trigger: dimensions, a remove
   * control. Rendered in every state so those nodes keep their identity. */
  overlay?: ReactNode;
  /** Replaces the trigger while the image is not ready. Keeps the frame and
   * `overlay` at the same positions across the pending-to-settled transition,
   * so a focused overlay control is updated rather than unmounted. */
  placeholder?: ReactNode;
  /** The frame element's test id (the tile itself). */
  frameTestId?: string;
  /** The trigger's test id (the open button). */
  triggerTestId?: string;
  /** Fill the frame's height too: the default for a fixed-size thumbnail
   * tile. Off, the trigger is as tall as its image. */
  fill?: boolean;
  /** Round and clip the trigger with the caller's tile radius, for a frame
   * that stops clipping at touch size. */
  radius?: "control" | "inherit";
}

/**
 * One image in a framed tile: the frame element, the ZoomableMedia trigger,
 * the image, and an optional caption, with slots for a caller-owned
 * placeholder and overlay (a remove control, dimensions). The larger view is
 * the caller's, so a thumbnail that opens a lightbox pairs this with
 * MediaLightbox. The transcript gallery and the composer's staged attachment
 * both compose this rather than rebuilding the tile markup apiece.
 */
export function ImageThumbnail({
  src,
  alt = "",
  onOpen,
  label,
  frameClassName,
  imageClassName,
  caption,
  captionClassName,
  captionTestId,
  width,
  height,
  loading,
  decoding,
  onImageError,
  overlay,
  placeholder,
  frameTestId,
  triggerTestId,
  fill = true,
  radius,
}: ImageThumbnailProps) {
  // The src whose load has already settled in this mount. Keyed by src rather
  // than a bare boolean so a new src clears the settled state on its own.
  const [loadedSrc, setLoadedSrc] = useState<string | null>(null);
  const loaded = src !== undefined && loadedSrc === src;
  const imageRef = useRef<HTMLImageElement | null>(null);
  // The intrinsic size reported by the load event, held until the reservation
  // has cleared so the measured box is the loaded one rather than the box the
  // cached reservation put on screen.
  const decodedSizeRef = useRef<{ src: string; naturalWidth: number; naturalHeight: number } | null>(null);
  // A fixed box (width and height given) already reserves its geometry; only
  // the intrinsic-size path needs a cached reservation.
  const reservation =
    src !== undefined && width === undefined && height === undefined && !loaded
      ? cachedImageDimensions(src)
      : undefined;
  const reservedStyle =
    reservation === undefined
      ? undefined
      : {
          width: `${
            reservation.renderedWidth > 0
              ? Math.min(reservation.renderedWidth, reservation.naturalWidth)
              : reservation.naturalWidth
          }px`,
          aspectRatio: `${reservation.naturalWidth} / ${reservation.naturalHeight}`,
        };

  // The reservation must not impose a constraint the loaded image does not
  // have, so it only carries the cached box and its aspect ratio. The caller's
  // own image class caps both states, and the loaded box (a gallery's 600px
  // cap, or a clipped narrow column) is what a later remount must reproduce.
  // Measure after the reservation clears: the load event fires while the
  // pending box is still applied, so its rectangle describes the reservation.
  useLayoutEffect(() => {
    const decoded = decodedSizeRef.current;
    if (!loaded || decoded === null) return;
    decodedSizeRef.current = null;
    const image = imageRef.current;
    if (image === null || decoded.src !== src || width !== undefined || height !== undefined) return;
    if (decoded.naturalWidth <= 0 || decoded.naturalHeight <= 0) return;
    rememberImageDimensions(src, {
      naturalWidth: decoded.naturalWidth,
      naturalHeight: decoded.naturalHeight,
      renderedWidth: image.getBoundingClientRect().width,
    });
  }, [loaded, src, width, height]);

  return (
    <div className={frameClassName} data-testid={frameTestId}>
      {placeholder ??
        (src !== undefined && onOpen !== undefined && (
          <ZoomableMedia label={label} fill={fill} radius={radius} onOpen={onOpen} data-testid={triggerTestId}>
            <img
              ref={imageRef}
              className={imageClassName}
              src={src}
              alt={alt}
              width={width}
              height={height}
              loading={loading}
              decoding={decoding}
              onError={onImageError}
              style={reservedStyle}
              onLoad={(event) => {
                const image = event.currentTarget;
                // A fixed-size tile already reserves its box, and its rendered
                // size is the tile's, so caching it would make a later
                // intrinsically sized use of the same src reserve the
                // thumbnail's dimensions. A broken image reports no intrinsic
                // size, and caching it would reserve a 0px box, the exact
                // collapse this cache prevents. The layout effect above records
                // the loaded box; this event only captures the intrinsic size.
                if (src !== undefined)
                  decodedSizeRef.current = {
                    src,
                    naturalWidth: image.naturalWidth,
                    naturalHeight: image.naturalHeight,
                  };
                setLoadedSrc(src);
              }}
            />
            {caption !== undefined && (
              <span className={captionClassName} data-testid={captionTestId}>
                {caption}
              </span>
            )}
          </ZoomableMedia>
        ))}
      {overlay}
    </div>
  );
}
