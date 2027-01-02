import type { AppwireClientLike, HarnessDescriptor, LaunchConfigLayer, Source } from "@evener/appwire-client";
import {
  attachmentMarkerKey,
  attachmentMarkerRanges,
  isLocalHost,
  mergeSlashCommands,
  parseSlashToken,
  slashCommandInvocation,
  stripMarkerAt,
  type TextSplice,
} from "@evener/appwire-client";
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useIPhoneShare } from "../../shell/iPhoneHost";
import { useMountAutofocus } from "../../shell/useMountAutofocus";
import type { useToasts } from "../../widgets";
import { filesFromClipboard } from "../session/composer/attachments/clipboard";
import { stagedIdsOf, type TextEditor, useAttachments } from "../session/composer/attachments/useAttachments";
import type { SkillEditorHandle } from "../session/composer/SkillEditor";
import { stagedImageRangesAddedBy } from "../session/composer/skillDocument";
import { useFileCompletion } from "../session/composer/useFileCompletion";
import { useSlashCompletion } from "../session/composer/useSlashCompletion";
import {
  prepareShareAppend,
  type SpawnDraft,
  savedFormHoldsShare,
  spawnDraftsStore,
  updateSpawnPrompt,
  useDraftField,
} from "./spawnDrafts";
import { PRE_SESSION_BUILTIN_IDS, spawnBuiltinCommands } from "./spawnSlashMenu";
import { useSpawnSlashCatalog } from "./useSpawnSlashCatalog";

export interface UseSpawnPromptComposerArgs {
  client: AppwireClientLike;
  draft: SpawnDraft;
  cwd: string;
  submittedSource: string;
  sources: Source[];
  nativeSettings: boolean;
  pluginSelectionSupported: boolean;
  combinedOverrides: LaunchConfigLayer;
  pluginRevision: number;
  prefillRevision: number;
  focused: boolean;
  busy: boolean;
  harness: string;
  harnessesHostSettled: string | null;
  selectedHarness: HarnessDescriptor | undefined;
  controllerFileInput: boolean;
  toasts: ReturnType<typeof useToasts>;
}

export function useSpawnPromptComposer({
  client,
  draft,
  cwd,
  submittedSource,
  sources,
  nativeSettings,
  pluginSelectionSupported,
  combinedOverrides,
  pluginRevision,
  prefillRevision,
  focused,
  busy,
  harness,
  harnessesHostSettled,
  selectedHarness,
  controllerFileInput,
  toasts,
}: UseSpawnPromptComposerArgs) {
  const [prompt] = useDraftField(draft, "prompt");
  const [skillNames] = useDraftField(draft, "skillNames");
  const [commandNames] = useDraftField(draft, "commandNames");
  const [mentions] = useDraftField(draft, "mentions");
  const [stagedImageRanges] = useDraftField(draft, "stagedImageRanges");
  // Markers that once had a tracked spelling keep that provenance after the
  // text change removes their range, so a late start cleanup does not fall
  // back to deleting an identical literal the person typed.
  const positionedStagedMarkers = useRef(new Set<string>());
  useLayoutEffect(() => {
    for (const range of stagedImageRanges ?? []) {
      positionedStagedMarkers.current.add(attachmentMarkerKey(range.kind, range.marker));
    }
  }, [stagedImageRanges]);
  const [missingAttachments] = useDraftField(draft, "missingAttachments");
  const [selectionRestoreRevision] = useDraftField(draft, "selectionRestoreRevision");
  const [restoreEpoch, setRestoreEpoch] = useState(0);
  // biome-ignore lint/correctness/useExhaustiveDependencies: project and URL changes authoritatively replace the editor document
  useLayoutEffect(() => {
    setRestoreEpoch((epoch) => epoch + 1);
  }, [draft.fields, prefillRevision]);

  const textareaRef = useRef<SkillEditorHandle>(null);
  // Writing the prompt is what starting an agent IS, so the caret starts
  // there rather than on whichever field happens to be first in the DOM. A
  // dedicated effect, not folded into the catalog loading below: an unrelated
  // fetch refactor must never silently change focus behavior.
  useMountAutofocus(textareaRef, focused);

  // Attachments reuse the composer's staged-image pipeline via a TextEditor
  // bridge over the prompt textarea (see Composer.tsx's own bridge for the
  // React controlled-input rationale). textRef mirrors `prompt` synchronously
  // so a late decode-failure callback never reverts newer typing.
  const textRef = useRef(prompt);
  textRef.current = prompt;
  const fileInputRef = useRef<HTMLInputElement>(null);
  const cursorRef = useRef<number | null>(null);

  const isCurrentDraft = () => spawnDraftsStore.getState().current?.fields === draft.fields;

  const updatePrompt = (next: string, splice?: TextSplice): void => {
    if (isCurrentDraft()) textRef.current = next;
    updateSpawnPrompt(draft, next, undefined, splice, stagedImageRangesAddedBy(next, splice));
  };

  useLayoutEffect(() => {
    if (cursorRef.current !== null && textareaRef.current) {
      textareaRef.current.setSelection(cursorRef.current);
      cursorRef.current = null;
    }
  });

  const textEditor: TextEditor = {
    read: () => {
      const text = draft.fields.getState().prompt;
      const cursor = isCurrentDraft()
        ? (cursorRef.current ?? textareaRef.current?.getCursor() ?? draft.fields.getState().prompt.length)
        : draft.fields.getState().prompt.length;
      // Preserve Spawn's existing insertion-at-caret behavior.
      return { text, cursor, selection: { start: cursor, end: cursor } };
    },
    write: (next, cursor, source, splice) => {
      updatePrompt(next, splice);
      // A pending submission can finish after this form unmounts. Its draft
      // owns restoration so the currently mounted editor sees the exact atoms.
      if (source === "submission")
        draft.fields.setState((fields) => ({ selectionRestoreRevision: fields.selectionRestoreRevision + 1 }));
      if (isCurrentDraft()) cursorRef.current = cursor;
    },
    stagedRangeFor: (marker, kind) => ({
      range: (draft.fields.getState().stagedImageRanges ?? []).find(
        (item) => item.marker === marker && (kind === undefined || (item.kind ?? "image") === kind),
      ),
      positioned:
        kind === undefined
          ? positionedStagedMarkers.current.has(`image:${marker}`) ||
            positionedStagedMarkers.current.has(`file:${marker}`)
          : positionedStagedMarkers.current.has(`${kind}:${marker}`),
    }),
  };

  const attachments = useAttachments(textEditor, draft.attachments);

  useIPhoneShare(focused && !busy ? "/new" : null, (id, text, files) => {
    if (draft.busyRef.current) return;
    const detached = spawnDraftsStore.getState().detachedShares;
    if (detached?.ids.includes(id) && detached.url === window.location.href) return;
    if (savedFormHoldsShare(id)) return;
    const current = draft.fields.getState();
    if (current.pendingShares.some((share) => share.id === id)) return;
    if (files.length === 0) {
      const { prompt: nextPrompt, start } = prepareShareAppend(draft, text);
      updatePrompt(nextPrompt);
      draft.fields.setState({
        pendingShares: [...draft.fields.getState().pendingShares, { id, text, start, stagedIds: [], filesBrought: 0 }],
        selectionRestoreRevision: current.selectionRestoreRevision + 1,
      });
      return;
    }
    const hasText = text.trim() !== "";
    const beforeIds = new Set(stagedIdsOf(draft.attachments.getState().items));
    attachments.ingestFiles(files, (message) => toasts.push("error", message, "attachment-rejected"), {
      insertAt: "end",
    });
    const shareStagedIds = stagedIdsOf(draft.attachments.getState().items).filter(
      (stagedId) => !beforeIds.has(stagedId),
    );
    const caption = hasText ? prepareShareAppend(draft, text) : null;
    if (caption !== null) updatePrompt(caption.prompt);
    draft.fields.setState({
      pendingShares: [
        ...draft.fields.getState().pendingShares,
        {
          id,
          text: hasText ? text : null,
          start: caption?.start ?? null,
          stagedIds: shareStagedIds,
          filesBrought: files.length,
        },
      ],
      selectionRestoreRevision: current.selectionRestoreRevision + 1,
    });
  });

  // The selected host resolves plugins for this cwd and these overrides.
  // The separate palette filters the controller's catalog by session.
  const slashCatalog = useSpawnSlashCatalog({
    client,
    cwd,
    host: submittedSource,
    harness,
    launchOverrides: combinedOverrides,
    pluginRevision,
    enabled: pluginSelectionSupported,
  });
  // Fail-soft: loading and error both render from the last (or empty)
  // response, never an empty loading flash or a guessed zero.
  const catalogResponse = slashCatalog.state.response ?? { commands: [], skills: [] };
  // Interaction honesty: while a same-cwd refresh is in flight — or the last
  // refresh errored — the hook retains the previous response, but the menu
  // must not offer rows the new config may have removed: a picked stale
  // entry would submit as literal text once the session no longer loads it.
  // Only ready rows complete; the pre-session builtins stay offered throughout.
  const slashCatalogResponse = slashCatalog.state.status === "ready" ? catalogResponse : { commands: [], skills: [] };
  // Pre-session builtins reserve their invocations: a catalog command or
  // skill addressing the same "/name" would display as the builtin but always
  // lose to it at submit (matchBuiltinInvocation runs first), so offering it
  // is a lie. Plugin-qualified "/plugin:name" invocations never collide and
  // pass through untouched.
  const builtinInvocations = new Set(PRE_SESSION_BUILTIN_IDS.map((id) => `/${id}`));
  const slashMenuCatalog = mergeSlashCommands(
    spawnBuiltinCommands(),
    slashCatalogResponse.commands.filter((command) => !builtinInvocations.has(slashCommandInvocation(command))),
    (slashCatalogResponse.skills ?? []).filter((skill) => !builtinInvocations.has(`/${skill.name}`)),
  );

  // The menu is only ever open when a token matched AND the merged catalog
  // has at least one fuzzy label hit for it - a matched-but-empty token
  // (e.g. "/zzz" against a real catalog) shows no menu at all, same as no
  // token matching. The pluginSelectionSupported gate is load-bearing: the
  // hook reports ready-empty for non-evener harnesses, but
  // spawnBuiltinCommands() merges unconditionally, so without it typing
  // "/goal" on an external harness would still open a one-row builtin menu
  // for a session that loads no plugins.
  const {
    setToken: setSlashToken,
    items: slashItems,
    open: slashOpen,
    activeKey: slashActiveKey,
    activeId: slashActiveId,
    listboxId: slashListboxId,
    commit: commitSlashCompletion,
    handleKeyDown: handleSlashKeyDown,
  } = useSlashCompletion({
    catalog: slashMenuCatalog,
    enabled: pluginSelectionSupported,
    initialToken: () => parseSlashToken(prompt, prompt.length),
    editorRef: textareaRef,
    textRef,
    textEditor,
    plainKeysOnly: true,
  });
  const fileCompletionHostReady =
    isLocalHost(submittedSource) || Boolean(sources.find((candidate) => candidate.id === submittedSource)?.online);
  const fileCompletionEnabled = nativeSettings && client !== null && cwd.trim() !== "" && fileCompletionHostReady;
  const fileTarget = useMemo(
    () => (cwd.trim() !== "" ? ({ kind: "cwd", host: submittedSource, cwd } as const) : null),
    [submittedSource, cwd],
  );
  const protectedMarkerRangesFor = useCallback(
    (maskedText: string) => {
      const items = draft.attachments.getState().items;
      if (items.length === 0) return [];
      const activeMarkers = new Set(items.map((item) => item.marker));
      return attachmentMarkerRanges(maskedText).filter((range) => activeMarkers.has(range.marker));
    },
    [draft.attachments],
  );
  const {
    token: fileToken,
    setToken: setFileToken,
    items: fileItems,
    open: fileOpen,
    showLoader: fileShowLoader,
    waitingForRows: filePending,
    truncated: fileTruncated,
    activeIndex: fileActiveIndex,
    activeId: fileActiveId,
    listboxId: fileListboxId,
    commit: commitFileCompletion,
    handleKeyDown: handleFileKeyDown,
    reset: resetFileCompletion,
  } = useFileCompletion({
    client,
    target: fileTarget,
    enabled: fileCompletionEnabled,
    editorRef: textareaRef,
    textRef,
    draft: prompt,
    plainKeysOnly: true,
    getProtectedRanges: () => protectedMarkerRangesFor(textRef.current),
  });
  const prevFileCompletionScopeRef = useRef({ submittedSource, cwd, draft });
  useEffect(() => {
    const prev = prevFileCompletionScopeRef.current;
    if (prev.submittedSource === submittedSource && prev.cwd === cwd && prev.draft === draft) return;
    prevFileCompletionScopeRef.current = { submittedSource, cwd, draft };
    resetFileCompletion();
  }, [submittedSource, cwd, draft, resetFileCompletion]);
  // URL writes bypass the keystroke path, including a prefill for the current
  // project. A restored draft should offer the same completion as typed text.
  // biome-ignore lint/correctness/useExhaustiveDependencies: prefillRevision triggers URL-only writes independently of keystrokes
  useEffect(() => {
    const text = draft.fields.getState().prompt;
    setSlashToken(parseSlashToken(text, text.length));
    setFileToken(null);
    cursorRef.current = null;
  }, [draft, prefillRevision]);
  // Completion can clear this draft through an older, unmounted form. Retire
  // the token from the current prompt, not from that form's stale continuation.
  useEffect(() => {
    if (prompt === "") {
      setSlashToken(null);
      setFileToken(null);
    }
  }, [prompt, setSlashToken, setFileToken]);

  const handlePaste = (event: React.ClipboardEvent<HTMLDivElement>): void => {
    const files = filesFromClipboard(event.clipboardData);
    if (files.length > 0) attachments.ingestFiles(files, (message) => toasts.push("error", message));
  };

  // Files are opt-in end to end: this controller's handshake, the selected
  // host's own catalog answer, and the selected harness must all say the start
  // path takes {type:"file"} items. Anything less holds Start - for a local and
  // a remote launch alike - and the staged files stay in the draft.
  const carriesFiles = attachments.items.some((item) => (item.kind ?? "image") === "file");
  const canStartWithFiles =
    controllerFileInput && harnessesHostSettled === submittedSource && selectedHarness?.fileInput === true;
  // References the saved form staged whose bytes did not come back with it.
  const unbackedReferences = (stagedImageRanges ?? []).filter((range) => {
    const key = attachmentMarkerKey(range.kind, range.marker);
    return (
      missingAttachments.includes(key) &&
      !attachments.items.some((item) => attachmentMarkerKey(item.kind, item.marker) === key)
    );
  });
  const hasUnbackedReference = unbackedReferences.length > 0;
  function removeUnbackedReferences(): void {
    for (const range of [...unbackedReferences].reverse()) {
      const { text, cursor } = textEditor.read();
      const stripped = stripMarkerAt(text, cursor, range);
      textEditor.write(stripped.value, stripped.cursor ?? cursor, undefined, stripped.splice);
    }
  }
  const fileStartBlocked = nativeSettings ? carriesFiles && !canStartWithFiles : attachments.items.length > 0;
  const emptyPrompt = prompt.trim() === "" && attachments.items.length === 0;

  return {
    prompt,
    skillNames,
    commandNames,
    mentions,
    stagedImageRanges,
    selectionRestoreRevision,
    restoreEpoch,
    positionedStagedMarkers,
    textareaRef,
    fileInputRef,
    textRef,
    catalogResponse,
    attachments,
    slashItems,
    slashOpen,
    slashActiveKey,
    slashActiveId,
    slashListboxId,
    setSlashToken,
    commitSlashCompletion,
    handleSlashKeyDown,
    fileToken,
    fileItems,
    fileOpen,
    fileShowLoader,
    filePending,
    fileTruncated,
    fileActiveIndex,
    fileActiveId,
    fileListboxId,
    setFileToken,
    commitFileCompletion,
    handleFileKeyDown,
    protectedMarkerRangesFor,
    updatePrompt,
    handlePaste,
    unbackedReferences,
    hasUnbackedReference,
    removeUnbackedReferences,
    fileStartBlocked,
    emptyPrompt,
  };
}
