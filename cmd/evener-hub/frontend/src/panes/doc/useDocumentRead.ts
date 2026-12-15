import {
  createDocumentReadDemand,
  DOC_IMAGE_MAX_BYTES,
  type DocFileContent,
  DocFileError,
  type DocFileErrorKind,
  type DocPort,
  type DocumentReadDemand,
  docImageReadURL,
  type FileReference,
  isImagePath,
  readDocFile,
} from "@evener/appwire-client/docContent";
import { useLayoutEffect, useRef, useState } from "react";
import { loadProtectedImage } from "../../authImage";
import { connectionStore, onConnectionNotification, readyConnectionTransition } from "../../stores/connection";
import { browserDocPort } from "./browserDocPort";

export interface DocumentReadState {
  readonly content: DocFileContent | undefined;
  readonly errorKind: DocFileErrorKind | undefined;
  readonly notice: string | undefined;
  readonly reference: FileReference;
  readonly imageGeneration: string | undefined;
  reload(): void;
}

interface Publication {
  identity: string;
  content?: DocFileContent;
  errorKind?: DocFileErrorKind;
  notice?: string;
  imageGeneration?: string;
}

interface RawRead {
  outcome: "success" | "transient" | "terminal";
  content?: DocFileContent;
}

export function useDocumentRead(
  session: string,
  reference: FileReference,
  reopen: number,
  visible: boolean,
  port: DocPort = browserDocPort,
): DocumentReadState {
  const identity = JSON.stringify([session, port.origin, reference]);
  const [publication, setPublication] = useState<Publication>();
  const current = useRef({ session, reference, port, identity, visible });
  const demand = useRef<DocumentReadDemand | undefined>(undefined);
  const abandonImage = useRef<(() => void) | undefined>(undefined);
  const previous = useRef({ identity, reopen });
  // The identity whose image is on screen. A failed refresh of that image keeps
  // it; an image that never displayed falls back to the raw file.
  const shownImage = useRef<string | undefined>(undefined);

  // Committed reads snapshot this binding. Rendering below independently
  // suppresses a previous identity, before any layout or passive effect runs.
  useLayoutEffect(() => {
    current.current = { session, reference, port, identity, visible };
  }, [session, reference, port, identity, visible]);

  useLayoutEffect(() => {
    const owner = createDocumentReadDemand(async (attempt) => {
      const captured = current.current;
      const canPublish = () => attempt.isCurrent() && current.current.identity === captured.identity;
      const publish = (next: Omit<Publication, "identity">, preserve = false) => {
        if (!canPublish()) return;
        setPublication((previousPublication) => ({
          ...(preserve && previousPublication?.identity === captured.identity ? previousPublication : {}),
          identity: captured.identity,
          ...next,
        }));
      };
      const readRawFile = async (): Promise<RawRead> => {
        try {
          const content = await readDocFile(captured.session, captured.reference.readTarget, captured.port);
          publish({ content });
          return { outcome: "success", content };
        } catch (error) {
          const errorKind = error instanceof DocFileError ? error.kind : "error";
          publish({ errorKind, notice: error instanceof Error ? error.message : String(error) }, true);
          return { outcome: errorKind === "error" ? "transient" : "terminal" };
        }
      };
      // A file-forced image (an upload over the inline byte cap) must come
      // through the raw file route: the pane shows its binary notice and
      // whole-file download rather than handing the image tag excess bytes.
      if (isImagePath(captured.reference.path) && captured.reference.forceFile !== true) {
        return new Promise((resolve) => {
          const image = new Image();
          let settled = false;
          let objectUrl: string | undefined;
          const finish = (loaded: boolean, abandoned = false) => {
            if (settled) return;
            settled = true;
            image.onload = null;
            image.onerror = null;
            abandonImage.current = undefined;
            if (objectUrl !== undefined) {
              URL.revokeObjectURL(objectUrl);
              objectUrl = undefined;
            }
            if (abandoned) {
              resolve("transient");
              return;
            }
            if (loaded) {
              // A retired probe's load says nothing about what the pane shows.
              if (canPublish()) shownImage.current = captured.identity;
              publish({ imageGeneration: attempt.generation });
              resolve("success");
              return;
            }
            // A retired probe must not fetch for a publication it cannot make.
            if (!canPublish()) {
              resolve("success");
              return;
            }
            // An image the pane cannot display still falls back to the bounded raw
            // read so the pane offers its file preview and whole-file download:
            // an upload whose filename looks like an image, or an ordinary image
            // above the image route's own cap. A failed refresh of the image
            // already on screen keeps that image instead.
            if (captured.reference.root === "attached" || shownImage.current !== captured.identity) {
              // An image probe carries no HTTP status, so an ordinary image the raw
              // route has not got yet keeps its paced retries. A readable fallback
              // keeps them too until the producer finishes the image, while the pane
              // shows that file; a total size past the image route's own ceiling
              // proves the probe can never load, so that fallback is final.
              void readRawFile().then(({ outcome, content }) => {
                if (captured.reference.root === "attached") return resolve(outcome);
                if (outcome !== "success") return resolve(outcome === "terminal" ? "transient" : outcome);
                resolve(
                  content?.totalBytes !== undefined && content.totalBytes > DOC_IMAGE_MAX_BYTES
                    ? "success"
                    : "transient",
                );
              });
              return;
            }
            publish(
              { errorKind: "error", notice: "Image could not be loaded from the session's working directory." },
              true,
            );
            resolve("transient");
          };
          abandonImage.current = () => {
            finish(false, true);
            image.removeAttribute("src");
          };
          image.onload = () => finish(true);
          image.onerror = () => finish(false);
          const source = docImageReadURL(
            captured.port.origin,
            captured.session,
            captured.reference.readTarget,
            attempt.generation,
          );
          loadProtectedImage(source).then(
            (resolved) => {
              if (settled) {
                if (resolved !== source) URL.revokeObjectURL(resolved);
                return;
              }
              if (resolved !== source) objectUrl = resolved;
              image.src = resolved;
            },
            () => finish(false),
          );
        });
      }
      return (await readRawFile()).outcome;
    });
    demand.current = owner;
    const updateActive = () =>
      owner.setActive(
        current.current.visible &&
          document.visibilityState !== "hidden" &&
          connectionStore.getState().state === "ready",
      );
    const unsubscribeConnection = connectionStore.subscribe((state, prior) => {
      updateActive();
      if (state.client !== prior.client && readyConnectionTransition(state, prior) && prior.state === "ready")
        owner.refresh();
    });
    // A resync names an exact session. There is no remote-attachment-ready
    // notification, so transient attachment failures also retain paced demand.
    const unsubscribeNotifications = onConnectionNotification((notification) => {
      if (notification.method === "evener/thread/resync" && notification.params.ref === current.current.session)
        owner.refresh();
    });
    document.addEventListener("visibilitychange", updateActive);
    updateActive();
    return () => {
      owner.dispose();
      demand.current = undefined;
      unsubscribeConnection();
      unsubscribeNotifications();
      document.removeEventListener("visibilitychange", updateActive);
      abandonImage.current?.();
    };
  }, []);

  useLayoutEffect(() => {
    const owner = demand.current;
    owner?.setActive(visible && document.visibilityState !== "hidden" && connectionStore.getState().state === "ready");
    if (previous.current.identity !== identity) {
      setPublication(undefined);
      shownImage.current = undefined;
      owner?.replace();
    } else if (previous.current.reopen !== reopen) owner?.refresh();
    previous.current = { identity, reopen };
  }, [identity, reopen, visible]);

  const displayed = publication?.identity === identity ? publication : undefined;
  return {
    content: displayed?.content,
    errorKind: displayed?.errorKind,
    notice: displayed?.notice,
    reference,
    imageGeneration: displayed?.imageGeneration,
    reload: () => demand.current?.refresh(),
  };
}
