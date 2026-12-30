import { hostIdOf, LOCAL_HOST } from "@evener/appwire-client";
import {
  createDocumentReadDemand,
  DOC_IMAGE_MAX_BYTES,
  type DocFileContent,
  DocFileError,
  type DocFileErrorKind,
  type DocumentReadDemand,
  docImageReadURL,
  type FileReference,
  isImagePath,
  readDocFile,
} from "@evener/appwire-client/docContent";
import { useLayoutEffect, useRef, useState } from "react";
import { usePaneDocument } from "../../shell/paneDocument";
import { connectionStore, onConnectionNotification, readyConnectionTransition } from "../../stores/connection";
import { browserDocPort, type PreviewPort } from "./browserDocPort";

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
  port: PreviewPort = browserDocPort,
  watchChanges = false,
): DocumentReadState {
  const paneDocument = usePaneDocument();
  const identity = JSON.stringify([session, port.origin, reference]);
  const [publication, setPublication] = useState<Publication>();
  const current = useRef({ session, reference, port, identity });
  const demand = useRef<DocumentReadDemand | undefined>(undefined);
  const abandonImage = useRef<(() => void) | undefined>(undefined);
  const previous = useRef({ identity, reopen });
  // The identity whose image is on screen. A failed refresh of that image keeps
  // it; an image that never displayed falls back to the raw file.
  const shownImage = useRef<string | undefined>(undefined);

  // Committed reads snapshot this binding. Rendering below independently
  // suppresses a previous identity, before any layout or passive effect runs.
  useLayoutEffect(() => {
    current.current = { session, reference, port, identity };
  }, [session, reference, port, identity]);

  useLayoutEffect(() => {
    // Shell commands and other editors can change a file without producing
    // an edit notification. Recheck visible mutable text after a successful
    // read, never superseding a slow read or the demand owner's retry loop.
    let watchedIdentity: string | undefined;
    let recheck: ReturnType<typeof setTimeout> | undefined;
    const owner = createDocumentReadDemand(async (attempt) => {
      clearTimeout(recheck);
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
      const target = captured.reference;
      const mutable =
        watchChanges && !isImagePath(target.path) && target.expectedSha === undefined && target.root !== "attached";
      const probeRemote = mutable && hostIdOf(captured.session) !== LOCAL_HOST && !!captured.port.version;
      const version = async () => {
        try {
          return await captured.port.version?.(captured.session, target.readTarget);
        } catch {
          return null;
        }
      };
      const scheduleRecheck = (baseline?: string | null) => {
        recheck = setTimeout(
          async () => {
            if (!canPublish()) return;
            if (baseline && (await version()) === baseline) {
              if (canPublish()) scheduleRecheck(baseline);
              return;
            }
            if (canPublish()) owner.refresh();
          },
          probeRemote && !baseline ? 60000 : 3000,
        );
      };
      const readRawFile = async (): Promise<RawRead> => {
        try {
          // Read metadata first so a write racing the preview cannot be
          // mistaken for a version whose bytes we already have.
          const baseline = probeRemote ? await version() : undefined;
          if (!canPublish()) return { outcome: "success" };
          const content = await readDocFile(captured.session, captured.reference.readTarget, captured.port, {
            expectedSha: captured.reference.expectedSha,
          });
          publish({ content });
          if (mutable && canPublish() && !content.binary) {
            watchedIdentity = captured.identity;
            scheduleRecheck(baseline);
          } else {
            watchedIdentity = undefined;
          }
          return { outcome: "success", content };
        } catch (error) {
          const errorKind = error instanceof DocFileError ? error.kind : "error";
          publish({ errorKind, notice: error instanceof Error ? error.message : String(error) }, true);
          // Regeneration can briefly remove a previously readable file.
          if (errorKind === "not-found" && watchedIdentity === captured.identity && canPublish()) scheduleRecheck();
          return { outcome: errorKind === "error" ? "transient" : "terminal" };
        }
      };
      // A file-forced image (an upload over the inline byte cap) must come
      // through the raw file route: the pane shows its binary notice and
      // whole-file download rather than handing the image tag excess bytes.
      if (isImagePath(captured.reference.path) && captured.reference.forceFile !== true) {
        let prefetched: RawRead | undefined;
        if (captured.reference.expectedSha !== undefined) {
          prefetched = await readRawFile();
          if (prefetched.outcome !== "success") return prefetched.outcome;
        }
        return new Promise((resolve) => {
          const image = new Image();
          let settled = false;
          const finish = (loaded: boolean, abandoned = false) => {
            if (settled) return;
            settled = true;
            image.onload = null;
            image.onerror = null;
            abandonImage.current = undefined;
            if (abandoned) {
              resolve("transient");
              return;
            }
            if (loaded) {
              // A retired probe's load says nothing about what the pane shows.
              if (canPublish()) shownImage.current = captured.identity;
              // A verified attachment prefetched its raw read for integrity;
              // keep that content so a mismatch stays visible above the image.
              publish({ imageGeneration: attempt.generation }, captured.reference.expectedSha !== undefined);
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
              const fallback = prefetched ?? readRawFile();
              void Promise.resolve(fallback).then(({ outcome, content }) => {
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
          image.src = docImageReadURL(
            captured.port.origin,
            captured.session,
            captured.reference.readTarget,
            attempt.generation,
          );
        });
      }
      return (await readRawFile()).outcome;
    });
    demand.current = owner;
    // A resync names an exact session. There is no remote-attachment-ready
    // notification, so transient attachment failures also retain paced demand.
    const unsubscribeNotifications = onConnectionNotification((notification) => {
      if (notification.method === "evener/thread/resync" && notification.params.ref === current.current.session)
        owner.refresh();
    });
    return () => {
      clearTimeout(recheck);
      owner.dispose();
      demand.current = undefined;
      unsubscribeNotifications();
      abandonImage.current?.();
    };
  }, [watchChanges]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: changing watchChanges replaces the demand owner above.
  useLayoutEffect(() => {
    const owner = demand.current;
    if (!owner) return;
    // Dockview moves the pane between windows without remounting it.
    // Keep its read in flight and move only the visibility subscription.
    const updateActive = () =>
      owner.setActive(
        visible && paneDocument.visibilityState !== "hidden" && connectionStore.getState().state === "ready",
      );
    const unsubscribeConnection = connectionStore.subscribe((state, prior) => {
      updateActive();
      if (state.client !== prior.client && readyConnectionTransition(state, prior) && prior.state === "ready")
        owner.refresh();
    });
    paneDocument.addEventListener("visibilitychange", updateActive);
    updateActive();
    return () => {
      unsubscribeConnection();
      paneDocument.removeEventListener("visibilitychange", updateActive);
    };
  }, [paneDocument, visible, watchChanges]);

  useLayoutEffect(() => {
    const owner = demand.current;
    if (previous.current.identity !== identity) {
      setPublication(undefined);
      shownImage.current = undefined;
      owner?.replace();
    } else if (previous.current.reopen !== reopen) owner?.refresh();
    previous.current = { identity, reopen };
  }, [identity, reopen]);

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
