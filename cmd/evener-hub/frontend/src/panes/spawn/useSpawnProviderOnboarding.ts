import type { ModelListResponse } from "@evener/appwire-client";
import { isLocalHost, matchBuiltinInvocation } from "@evener/appwire-client";
import { type MutableRefObject, type RefObject, useCallback, useEffect, useRef, useState } from "react";
import type { SkillEditorHandle } from "../session/composer/SkillEditor";
import { useConnectProviderDialogChunk } from "../settings/sections/credentials/ConnectProviderDialogBoundary";
import { type SpawnDraft, spawnDraftsStore, useDraftField } from "./spawnDrafts";
import type { CompletionOwned, ProviderCompletionAttempt } from "./spawnFormModel";
import { spawnBuiltinCommands } from "./spawnSlashMenu";

export interface UseSpawnProviderOnboardingArgs {
  draft: SpawnDraft;
  submittedSource: string;
  harness: string;
  cwd: string;
  providerSetupRetry: () => Promise<unknown>;
  loadModelList: (refresh?: boolean) => Promise<ModelListResponse>;
  filterCatalog: (response: ModelListResponse) => ModelListResponse;
  clearModelListCache: () => void;
  credentialChangeGenerationRef: MutableRefObject<number>;
  completionOwnerRef: MutableRefObject<CompletionOwned | null>;
  completionGenerationRef: MutableRefObject<number>;
  textareaRef: RefObject<SkillEditorHandle | null>;
  setModel: (next: string) => void;
  setStaleNotice: (next: string | null) => void;
}

export function useSpawnProviderOnboarding({
  draft,
  submittedSource,
  harness,
  cwd,
  providerSetupRetry,
  loadModelList,
  filterCatalog,
  clearModelListCache,
  credentialChangeGenerationRef,
  completionOwnerRef,
  completionGenerationRef,
  textareaRef,
  setModel,
  setStaleNotice,
}: UseSpawnProviderOnboardingArgs) {
  // The generation of the attempt whose dialog is mounted, or null. It is the
  // attempt's generation rather than a bare flag so a revocation can close
  // exactly the dialog it retired: a cleanup that runs after a replacement
  // setup opened must leave that newer owner alone.
  const [connectingProvider, setConnectingProvider] = useState<number | null>(null);
  // The draft remembers which source/harness/cwd scope entered onboarding, so
  // the uncredentialed-default fallback stays suppressed there across a pane
  // remount. It is one field per draft (not a pane-wide set), which is what
  // keeps draft B from forgetting draft A: each draft owns its own scope.
  const [providerConnectionScope, setProviderConnectionScope] = useDraftField(draft, "providerConnectionScope");
  const providerCompletion = useRef<ProviderCompletionAttempt | null>(null);

  const closeProviderSetup = useCallback(() => {
    providerCompletion.current = null;
    completionOwnerRef.current = null;
    setConnectingProvider(null);
  }, [completionOwnerRef]);

  // ConnectProviderDialog is a CONTROLLER-scoped editor: it reads and writes the
  // package store's top-level fields and issues its auth/test flows on the plain
  // connection, so it can only configure the controller's own hub. A remote
  // host's registry lives in that host's own partition (useProviderSetup) and
  // can only be configured on the host itself, so the connect action is offered
  // for the controller only - opening it while a remote target is selected
  // would "connect" the wrong machine and leave the remote spawn blocked with
  // Start still disabled.
  const providerSetupIsLocal = isLocalHost(submittedSource);
  // A target switch while the dialog is open must not leave it mounted over the
  // newly selected host (or re-open it when the controller is chosen again).
  const providerDialogHostRef = useRef(submittedSource);
  useEffect(() => {
    if (providerDialogHostRef.current === submittedSource) return;
    providerDialogHostRef.current = submittedSource;
    providerCompletion.current = null;
    completionOwnerRef.current = null;
    setConnectingProvider(null);
  }, [submittedSource, completionOwnerRef]);

  // The chunk hook owns the lazy payload and its cache-busted retry state;
  // see ConnectProviderDialogBoundary.tsx.
  const {
    Dialog: ProviderDialog,
    retry: retryProviderDialog,
    reloadAvailable: dialogReloadAvailable,
    version: dialogChunkVersion,
  } = useConnectProviderDialogChunk();

  // The draft's own connection flow suppresses the fallback only in the exact
  // source/harness/directory scope that entered setup. An explicit choice made
  // elsewhere, or a later scope, keeps the ordinary fallback.
  const providerConnectionScopeMatches =
    providerConnectionScope !== null &&
    providerConnectionScope.source === submittedSource &&
    providerConnectionScope.harness === harness &&
    providerConnectionScope.cwd === cwd;

  // Entering onboarding records the draft's own scope; the fallback below is
  // suppressed for exactly that source+harness+directory. A later scope in the
  // same pane mount still gets its own default, and a connection-driven
  // re-render - which never changes the draft scope - cannot clear the choice.
  // The attempt object is what binds the eventual completion to THIS draft,
  // host, harness and directory: any change revokes it (see the ownership
  // effect below), so A -> B -> A cannot revive an old result.
  const openProviderSetup = useCallback(() => {
    const fields = draft.fields.getState();
    setProviderConnectionScope({ source: submittedSource, harness: fields.harness, cwd: draft.cwd });
    const attempt: ProviderCompletionAttempt = {
      draft,
      source: submittedSource,
      harness: fields.harness,
      cwd: draft.cwd,
      modelChoiceRevision: fields.modelChoiceRevision,
      generation: ++completionGenerationRef.current,
    };
    providerCompletion.current = attempt;
    // The flow owns its originating draft from the moment setup opens: the
    // connector's own listing refresh during submit is part of the same
    // operation and must not undo a preserved choice before the access check
    // even succeeds.
    completionOwnerRef.current = { attempt, outstanding: 0, finished: false };
    setConnectingProvider(attempt.generation);
  }, [draft, submittedSource, setProviderConnectionScope, completionGenerationRef, completionOwnerRef]);

  // The completion belongs to the attempt, not to the pane: leaving this draft,
  // changing the host/harness/directory it was opened from, navigating away or
  // unmounting retires it. Cleanup on each dependency change is what makes an
  // A -> B -> A round trip unable to revive A's old completion.
  // biome-ignore lint/correctness/useExhaustiveDependencies: draft/host/harness/directory are deliberate revocation triggers - the body retires the attempt, but must re-run whenever they change
  useEffect(() => {
    const revoke = () => {
      const retired = providerCompletion.current?.generation ?? null;
      providerCompletion.current = null;
      completionOwnerRef.current = null;
      // Dismiss the originating dialog with its attempt. Ownership is the
      // generation, so a replacement dialog opened between this revocation's
      // commit and its cleanup is not closed with it.
      setConnectingProvider((owner) => (owner !== null && owner === retired ? null : owner));
    };
    window.addEventListener("popstate", revoke);
    return () => {
      window.removeEventListener("popstate", revoke);
      revoke();
    };
  }, [draft, submittedSource, harness, cwd]);

  // A successful access check returns to the draft that opened setup. The
  // connector has already retired its own operation; here we close the dialog
  // first, refresh the instance and catalog owners, and only then consider one
  // automatic model. Every step is fenced by the originating attempt, so a
  // late result cannot close a newer dialog, act on another draft or overwrite
  // a later choice.
  const providerConnected = useCallback(
    (name?: string) => {
      const attempt = providerCompletion.current;
      if (attempt === null || attempt.generation !== completionGenerationRef.current) return;
      const fields = attempt.draft.fields.getState();
      if (
        spawnDraftsStore.getState().current !== attempt.draft ||
        fields.harness !== attempt.harness ||
        fields.source !== attempt.source ||
        attempt.draft.cwd !== attempt.cwd
      ) {
        return;
      }
      // Restore focus to the composer only while this flow still owns it: the
      // dialog must still hold focus at the moment it closes.
      const dialog = document.querySelector('[role="dialog"]');
      // A disabled submit during saving/checking blurs to the document body:
      // that is the flow's own busy transition, not the person leaving setup.
      // Body focus therefore still counts as owned; a deliberate move to any
      // other control outside the dialog does not, and keeps that control.
      const activeElement = document.activeElement;
      const ownsFocus =
        dialog !== null &&
        (activeElement === null || activeElement === document.body || dialog.contains(activeElement));
      setConnectingProvider(null);
      clearModelListCache();
      const credentialGenerationAtRequest = credentialChangeGenerationRef.current;
      const existing = completionOwnerRef.current;
      const owned =
        existing !== null && existing.attempt === attempt ? existing : { attempt, outstanding: 0, finished: false };
      owned.finished = false;
      completionOwnerRef.current = owned;
      void (async () => {
        try {
          try {
            await providerSetupRetry();
          } catch {
            return;
          }
          if (providerCompletion.current !== attempt) return;
          let response: ModelListResponse;
          try {
            response = await loadModelList(true);
          } catch {
            // A failed fresh discovery leaves the ordinary inline model recovery
            // in charge; cached rows may still display, but they are not evidence.
            return;
          }
          if (providerCompletion.current !== attempt) return;
          if (credentialChangeGenerationRef.current !== credentialGenerationAtRequest) return;
          if (spawnDraftsStore.getState().current !== attempt.draft) return;
          const current = attempt.draft.fields.getState();
          if (
            current.harness !== attempt.harness ||
            current.source !== attempt.source ||
            attempt.draft.cwd !== attempt.cwd ||
            current.modelChoiceRevision !== attempt.modelChoiceRevision
          ) {
            return;
          }
          // Only an untouched first run may adopt: a saved model (revision 1) or
          // any explicit choice (even empty) is preserved as the person left it.
          if (attempt.modelChoiceRevision !== 0) return;
          // A /model invocation is explicit intent too, bare included.
          if (matchBuiltinInvocation(current.prompt, spawnBuiltinCommands())?.command.id === "model") return;
          if (name === undefined || name.trim() === "") return;
          const marked = (filterCatalog(response).data ?? []).filter(
            (model) => model.instanceDefault === true && model.provider === name,
          );
          if (marked.length !== 1) return;
          const chosen = marked[0];
          if (chosen === undefined) return;
          // Not handleModelChange/saveDefaults: automatic adoption is draft-local
          // and must not record an explicit choice or persist a global default.
          setStaleNotice(null);
          setModel(`${chosen.provider}/${chosen.model}`);
        } finally {
          // The attempt and its protection are copies of THIS operation, not a
          // standing flag: once its own refresh work is over, later ordinary
          // refreshes get the usual validation back.
          if (providerCompletion.current === attempt) providerCompletion.current = null;
          owned.finished = true;
          if (owned.outstanding === 0 && completionOwnerRef.current === owned) completionOwnerRef.current = null;
        }
      })();
      if (ownsFocus) {
        queueMicrotask(() => {
          if (spawnDraftsStore.getState().current !== attempt.draft) return;
          if (document.querySelector('[role="dialog"]') !== null) return;
          textareaRef.current?.focus();
        });
      }
    },
    [
      providerSetupRetry,
      loadModelList,
      filterCatalog,
      clearModelListCache,
      credentialChangeGenerationRef,
      completionGenerationRef,
      completionOwnerRef,
      textareaRef,
      setModel,
      setStaleNotice,
    ],
  );

  return {
    connectingProvider,
    providerSetupIsLocal,
    providerConnectionScopeMatches,
    ProviderDialog,
    retryProviderDialog,
    dialogReloadAvailable,
    dialogChunkVersion,
    openProviderSetup,
    closeProviderSetup,
    providerConnected,
  };
}
