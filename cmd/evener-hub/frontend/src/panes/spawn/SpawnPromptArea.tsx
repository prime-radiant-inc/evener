import type {
  ComposerMention,
  HarnessConfigOption,
  HarnessDiagnostic,
  ImageMarkerRange,
  SpawnSlashCatalogResponse,
} from "@evener/appwire-client";
import { slashCommandInvocation } from "@evener/appwire-client";
import { type JSX, memo, type RefObject, useState } from "react";
import { usePaneDocument } from "../../shell/paneDocument";
import { useVisibleInterval } from "../../shell/useVisibleInterval";
import {
  Button,
  CloseIcon,
  Dropzone,
  IconButton,
  InlineNotice,
  Loader,
  type ModelCatalog,
  type ModelCatalogEntry,
  PromptCard,
  SendIcon,
  Tooltip,
  type useToasts,
} from "../../widgets";
import { HarnessDiagnosticNotice } from "../harness/HarnessDiagnosticNotice";
import { ModelSwitchTrigger } from "../session/chrome/ModelSwitchTrigger";
import { ReasoningEffortControl } from "../session/chrome/ReasoningEffortControl";
import { AttachmentTile } from "../session/composer/AttachmentTile";
import { AttachControl } from "../session/composer/attachments/AttachControl";
import { ImagePickerInput } from "../session/composer/attachments/ImagePickerInput";
import type { useAttachments } from "../session/composer/attachments/useAttachments";
import { FileCompletionMenu } from "../session/composer/FileCompletionMenu";
import { SkillEditor, type SkillEditorHandle, type SkillEditorValue } from "../session/composer/SkillEditor";
import { SlashCompletionMenu } from "../session/composer/SlashCompletionMenu";
import { maskSkillAtoms } from "../session/composer/skillDocument";
import { UnbackedAttachmentNotice } from "../session/composer/UnbackedAttachmentNotice";
import { resolveCompletionTokens, type useFileCompletion } from "../session/composer/useFileCompletion";
import type { useSlashCompletion } from "../session/composer/useSlashCompletion";
import { CLASS } from "./spawnClasses";
import { type SpawnDraft, updateSpawnPrompt } from "./spawnDrafts";

// The one model slot in the composer's control row. Native models and an ACP
// harness's advertised options both render here, so the shared widget and the
// slot's placement cannot drift apart.
function ComposerModelSlot({
  state,
  label,
  value,
  loadCatalog,
  refreshKey,
  onPick,
  onOpenConnection,
}: {
  state: string;
  label: string;
  value: string;
  loadCatalog: (refresh?: boolean) => Promise<ModelCatalog>;
  refreshKey?: unknown;
  onPick: (entry: ModelCatalogEntry) => void;
  onOpenConnection?: () => void;
}) {
  return (
    <span className={CLASS.modelTrigger} data-testid="spawn-model-slot" data-state={state}>
      <ModelSwitchTrigger
        fill
        shrink
        label={label}
        value={value}
        loadCatalog={loadCatalog}
        refreshKey={refreshKey}
        onPick={onPick}
        onOpenConnection={onOpenConnection}
        data-testid="spawn-model-trigger"
        valueTestId="spawn-model-value"
      />
    </span>
  );
}

// StartingLoader owns the busy elapsed clock: it ticks its own `now` once a
// second while mounted and renders the SAME Loader the pane rendered inline
// (label "Starting", startedAt as stamped by the submit). Mounted only while
// `busy`, so the interval exists exactly as long as the old pane-level effect
// ran it - but a tick re-renders this leaf alone, never the whole pane.
const StartingLoader = memo(function StartingLoader({ startedAt }: { startedAt: number }): JSX.Element {
  const [now, setNow] = useState(() => Date.now());
  const ownerDocument = usePaneDocument();
  // The elapsed label is a rendering clock: a hidden tab is not reading it,
  // and the resume tick keeps the first visible frame's seconds exact. It
  // watches the spawn pane's own document, so a popout keeps counting.
  useVisibleInterval(() => setNow(Date.now()), 1000, true, ownerDocument);
  return <Loader label="Starting" startedAt={startedAt} now={now} />;
});

export interface SpawnPromptAreaProps {
  draft: SpawnDraft;
  nativeSettings: boolean;
  acceptsAttachments: boolean;
  prompt: string;
  skillNames: string[];
  commandNames: string[];
  mentions: ComposerMention[] | undefined;
  stagedImageRanges: ImageMarkerRange[] | undefined;
  restoreEpoch: number;
  selectionRestoreRevision: number;
  textareaRef: RefObject<SkillEditorHandle | null>;
  fileInputRef: RefObject<HTMLInputElement | null>;
  textRef: React.MutableRefObject<string>;
  catalogResponse: SpawnSlashCatalogResponse;
  attachments: ReturnType<typeof useAttachments>;
  slashOpen: boolean;
  slashListboxId: string;
  slashItems: ReturnType<typeof useSlashCompletion>["items"];
  slashActiveKey: string | undefined;
  slashActiveId: string | null | undefined;
  setSlashToken: ReturnType<typeof useSlashCompletion>["setToken"];
  commitSlashCompletion: ReturnType<typeof useSlashCompletion>["commit"];
  fileOpen: boolean;
  fileListboxId: string;
  fileQuery: string;
  fileItems: ReturnType<typeof useFileCompletion>["items"];
  fileActiveIndex: number;
  fileActiveId: string | null;
  fileShowLoader: boolean;
  fileTruncated: boolean;
  setFileToken: ReturnType<typeof useFileCompletion>["setToken"];
  commitFileCompletion: ReturnType<typeof useFileCompletion>["commit"];
  protectedMarkerRangesFor: (maskedText: string) => ImageMarkerRange[];
  onPromptKeyDown: (event: React.KeyboardEvent<HTMLDivElement>) => void;
  onPaste: (event: React.ClipboardEvent<HTMLDivElement>) => void;
  modelTriggerState: string;
  modelTriggerLabel: string;
  draftModel: string;
  loadCatalog: (refresh?: boolean) => Promise<ModelCatalog>;
  modelListRevision: number;
  onPickModel: (entry: ModelCatalogEntry) => void;
  onOpenConnection: (() => void) | undefined;
  effortLevels: string[];
  activeReasoningEffort: string;
  effortDefault: string | undefined;
  onEffortChange: (next: string) => void;
  effortDisabled: boolean;
  acpModelOption: HarnessConfigOption | undefined;
  acpModelPicker: { label: string; load: () => Promise<ModelCatalog> } | null;
  acpModelExplicit: boolean;
  acpModelLabel: string;
  acpModelValue: string;
  acpEffortOption: HarnessConfigOption | undefined;
  acpEffortLevels: string[];
  acpEffortExplicit: boolean;
  acpEffortChoiceLabel: string;
  acpEffortDefaultLabel: string;
  acpEffortOptions: { value: string; label: string }[];
  onHarnessOptionChoice: (optionId: string, value: string) => void;
  busy: boolean;
  busyStartedAt: number | null;
  startBlocked: boolean;
  startBlockedReason: string | undefined;
  startTooltip: string;
  onSpawn: () => void;
  fileStartBlocked: boolean;
  hasUnbackedReference: boolean;
  unbackedReferences: ImageMarkerRange[];
  onRemoveUnbackedReferences: () => void;
  settingsNotKept: boolean;
  onDismissSettingsNotKept: () => void;
  startDiagnostic: { diagnostic: HarnessDiagnostic; text: string } | undefined;
  modelRequired: boolean;
  sessionModelExcluded: boolean;
  providerRequired: boolean;
  noDefaultModel: boolean;
  hostCatalogErrorText: string;
  onRetryHostCatalogs: () => void;
  toasts: ReturnType<typeof useToasts>;
}

export function SpawnPromptArea({
  draft,
  nativeSettings,
  acceptsAttachments,
  prompt,
  skillNames,
  commandNames,
  mentions,
  stagedImageRanges,
  restoreEpoch,
  selectionRestoreRevision,
  textareaRef,
  fileInputRef,
  textRef,
  catalogResponse,
  attachments,
  slashOpen,
  slashListboxId,
  slashItems,
  slashActiveKey,
  slashActiveId,
  setSlashToken,
  commitSlashCompletion,
  fileOpen,
  fileListboxId,
  fileQuery,
  fileItems,
  fileActiveIndex,
  fileActiveId,
  fileShowLoader,
  fileTruncated,
  setFileToken,
  commitFileCompletion,
  protectedMarkerRangesFor,
  onPromptKeyDown,
  onPaste,
  modelTriggerState,
  modelTriggerLabel,
  draftModel,
  loadCatalog,
  modelListRevision,
  onPickModel,
  onOpenConnection,
  effortLevels,
  activeReasoningEffort,
  effortDefault,
  onEffortChange,
  effortDisabled,
  acpModelOption,
  acpModelPicker,
  acpModelExplicit,
  acpModelLabel,
  acpModelValue,
  acpEffortOption,
  acpEffortLevels,
  acpEffortExplicit,
  acpEffortChoiceLabel,
  acpEffortDefaultLabel,
  acpEffortOptions,
  onHarnessOptionChoice,
  busy,
  busyStartedAt,
  startBlocked,
  startBlockedReason,
  startTooltip,
  onSpawn,
  fileStartBlocked,
  hasUnbackedReference,
  unbackedReferences,
  onRemoveUnbackedReferences,
  settingsNotKept,
  onDismissSettingsNotKept,
  startDiagnostic,
  modelRequired,
  sessionModelExcluded,
  providerRequired,
  noDefaultModel,
  hostCatalogErrorText,
  onRetryHostCatalogs,
  toasts,
}: SpawnPromptAreaProps) {
  return (
    <>
      {/* The prompt shares its card and attachment controls with the session composer. */}
      {/* The positioned anchor for the inline slash menu above the card -
          PromptCard's props are field/leading/actions only, so the menu
          cannot go inside it (nor is Composer's own menu inside its card
          either - it sits in Composer.tsx's positioned .formAnchor
          wrapper). Rendered as this wrapper's first child, mirroring
          Composer's anchor-above-card placement. */}
      <div className={CLASS.promptAnchor}>
        {slashOpen && (
          <SlashCompletionMenu
            id={slashListboxId}
            items={slashItems}
            activeKey={slashActiveKey}
            onSelect={commitSlashCompletion}
          />
        )}
        {fileOpen && (
          <FileCompletionMenu
            id={fileListboxId}
            query={fileQuery}
            items={fileItems}
            highlightedIndex={fileActiveIndex}
            placement="below"
            showLoader={fileShowLoader}
            truncated={fileTruncated}
            onSelect={commitFileCompletion}
          />
        )}
        <Dropzone
          disabled={!acceptsAttachments}
          onFiles={(files) => attachments.ingestFiles(files, (message) => toasts.push("error", message))}
        >
          <PromptCard
            data-testid="spawn-prompt-card"
            controlsTestId="spawn-controls"
            field={
              <SkillEditor
                ref={textareaRef}
                value={
                  nativeSettings
                    ? { text: prompt, skillNames, commandNames, mentions, stagedImageRanges }
                    : { text: prompt, skillNames: [], stagedImageRanges }
                }
                restoreEpoch={restoreEpoch + selectionRestoreRevision}
                aria-controls={slashActiveId ? slashListboxId : fileOpen ? fileListboxId : undefined}
                aria-activedescendant={slashActiveId ?? fileActiveId ?? undefined}
                skillDetails={(name) =>
                  catalogResponse.skills?.find((item) => item.name === name)?.description ??
                  `${name} — no longer in this launch catalog`
                }
                commandDetails={(name) =>
                  catalogResponse.commands.find((item) => slashCommandInvocation(item) === `/${name}`)?.description ??
                  `${name} — no longer in this launch catalog`
                }
                onChange={(value: SkillEditorValue, caret, meta) => {
                  textRef.current = value.text;
                  updateSpawnPrompt(draft, nativeSettings ? value : value.text, meta?.replacedRange, meta?.splice);
                  const masked = maskSkillAtoms(value);
                  const tokens = resolveCompletionTokens(
                    masked,
                    caret,
                    Boolean(meta?.isPaste),
                    protectedMarkerRangesFor(masked),
                  );
                  setSlashToken(tokens.slashToken);
                  setFileToken(tokens.fileToken);
                }}
                onSelectionChange={(caret) => {
                  const fields = draft.fields.getState();
                  const masked = maskSkillAtoms({
                    text: fields.prompt,
                    skillNames: fields.skillNames,
                    commandNames: fields.commandNames,
                    mentions: fields.mentions,
                  });
                  const tokens = resolveCompletionTokens(masked, caret, false, protectedMarkerRangesFor(masked));
                  setSlashToken(tokens.slashToken);
                  setFileToken(tokens.fileToken);
                }}
                onKeyDown={onPromptKeyDown}
                onPaste={acceptsAttachments ? onPaste : undefined}
                // Blur is the slash menu's own "clicked/tabbed away
                // entirely" close: without it a Tab-away leaves a stale
                // menu. SlashCompletionMenu's own options preventDefault()
                // on their mousedown specifically so a MOUSE click on an
                // option never reaches this handler in the first place -
                // see that component's own comment - so this only ever
                // fires for a genuine "focus left the field".
                onBlur={() => {
                  setSlashToken(null);
                  setFileToken(null);
                }}
                placeholder="Describe the task. Use @ for files or / for commands."
                aria-label="Prompt"
                // The PromptCard around it draws the one border this field
                // needs and owns the focus ring - without this the field drew
                // its own box inside the card's, and its resize grabber floated
                // loose in the corner between them.
                // The page's primary input, so it opens at a size worth writing
                // in rather than growing into one while keeping the settings
                // list tight below it.
                minLines={4}
              />
            }
            leading={
              /* The composer's own leading cluster (Composer.tsx's .leading):
                 attach at the start, then the model trigger hugged to effort
                 at the far end. All stay INSIDE the card's control row at
                 every width - choosing a model and an effort is the same act
                 wherever it happens, so it is the same component
                 (ModelSwitchTrigger) and the same StatusRow quiet-effort
                 recipe rather than a bespoke boxed variant below the card. */
              nativeSettings ? (
                <div className={CLASS.leading}>
                  <AttachControl inputRef={fileInputRef} testId="spawn-attach" />
                  <ComposerModelSlot
                    state={modelTriggerState}
                    label={modelTriggerLabel === "(default)" ? "Model" : modelTriggerLabel}
                    value={draftModel}
                    loadCatalog={loadCatalog}
                    refreshKey={modelListRevision}
                    onPick={onPickModel}
                    onOpenConnection={onOpenConnection}
                  />
                  {/* The selected model's ladder, the fallback when the catalog
                    can't say, and a disabled control when the model cannot
                    reason at all (effortDisabled) rather than no control -
                    pre-launch the setting is still discoverable beside the
                    model it belongs to. The card always offers an explicit
                    off, even when the ladder does not name "none". */}
                  <ReasoningEffortControl
                    levels={effortLevels}
                    current={activeReasoningEffort}
                    defaultLevel={effortDefault}
                    onChange={onEffortChange}
                    testId="spawn-effort"
                    id="spawn-reasoning-effort"
                    ariaLabel="Prompt reasoning effort"
                    disabled={effortDisabled}
                    offerNone
                  />
                </div>
              ) : (
                (acpModelOption || acpEffortOption) && (
                  <div className={CLASS.leading}>
                    {/* Same widget and slot as the regular branch; only the catalog
                        source and the pick's meaning differ. */}
                    {acpModelOption && acpModelPicker && (
                      <ComposerModelSlot
                        state={acpModelExplicit ? "chosen" : "default"}
                        label={acpModelLabel}
                        value={acpModelValue}
                        loadCatalog={acpModelPicker.load}
                        onPick={(entry) => onHarnessOptionChoice(acpModelOption.id, entry.model)}
                      />
                    )}
                    {acpEffortOption && (
                      <ReasoningEffortControl
                        levels={acpEffortLevels}
                        current={acpEffortExplicit ? acpEffortChoiceLabel : ""}
                        defaultLevel={acpEffortDefaultLabel || undefined}
                        onChange={(label) => {
                          const chosen = acpEffortOptions.find((option) => (option.label || option.value) === label);
                          onHarnessOptionChoice(acpEffortOption.id, chosen?.value ?? label);
                        }}
                        testId="spawn-effort"
                        id="spawn-reasoning-effort"
                        ariaLabel="Prompt reasoning effort"
                      />
                    )}
                  </div>
                )
              )
            }
            actions={
              <Tooltip label={startTooltip}>
                {busy ? (
                  <Button variant="primary" size="xs" data-testid="spawn-submit" aria-label="Start" disabled>
                    <StartingLoader startedAt={busyStartedAt ?? Date.now()} />
                  </Button>
                ) : (
                  <IconButton
                    variant="primary"
                    size="xs"
                    data-testid="spawn-submit"
                    data-compact-action=""
                    label="Start"
                    icon={<SendIcon />}
                    onClick={onSpawn}
                    disabled={startBlocked}
                  />
                )}
              </Tooltip>
            }
          />
        </Dropzone>
      </div>
      {startBlockedReason !== undefined && !fileStartBlocked && (
        <p className={CLASS.startReason} data-testid="spawn-start-reason">
          {startBlockedReason}
        </p>
      )}
      {fileStartBlocked && (
        <InlineNotice tone="danger" live="off" data-testid="spawn-file-unsupported">
          This harness can't take the staged attachments. Remove them to start, or choose a harness that accepts them.
        </InlineNotice>
      )}
      {hasUnbackedReference && (
        <UnbackedAttachmentNotice
          data-testid="spawn-unbacked-attachment"
          references={unbackedReferences}
          acceptsAttachments={acceptsAttachments}
          onRemove={onRemoveUnbackedReferences}
        />
      )}
      {settingsNotKept && (
        <InlineNotice
          live="off"
          data-testid="spawn-settings-not-kept"
          action={
            <IconButton
              label="Dismiss notice"
              icon={<CloseIcon />}
              variant="quiet"
              size="sm"
              data-testid="spawn-settings-not-kept-dismiss"
              onClick={onDismissSettingsNotKept}
            />
          }
        >
          Environment values and inline MCP servers are not kept in the browser and must be entered again.
        </InlineNotice>
      )}
      {startDiagnostic && (
        <HarnessDiagnosticNotice
          data-testid="spawn-harness-diagnostic"
          diagnostic={startDiagnostic.diagnostic}
          text={startDiagnostic.text}
        />
      )}

      {/* The same AttachmentTile the session composer draws (kata kbg7):
          staging an image is one act, so it looks like one thing whichever
          surface starts it. The tile is also the whole pending signal - it
          deliberately says nothing in words, since a pending attachment
          resolves in a few frames and this UI cannot report progress it
          does not have (widgets/skeleton's honest-liveness rule). */}
      {attachments.items.length > 0 && (
        <div className={CLASS.attachments} data-testid="spawn-attachments">
          {attachments.items.map((item) => (
            <AttachmentTile
              key={item.marker}
              item={item}
              onRemove={() => {
                // The share keeps the tile's id, which the launch no longer
                // carries, so a removed tile can never claim a placement.
                attachments.removeItem(item.marker, item.kind);
              }}
            />
          ))}
        </div>
      )}

      {/* The modelRequired note lives with the card's own model trigger
          above: it explains why Start is disabled, so it sits beside the
          control it names rather than in a form row that no longer exists. */}
      {(modelRequired || sessionModelExcluded) && !providerRequired && (
        <InlineNotice live="alert" data-reason={noDefaultModel ? "no-default-model" : "provider-model"}>
          {noDefaultModel
            ? "This hub has no default model configured — choose one to start."
            : "Choose one of the connected provider's models to start."}
        </InlineNotice>
      )}

      {hostCatalogErrorText !== "" && (
        <InlineNotice
          tone="danger"
          live="status"
          data-testid="spawn-host-catalog-error"
          action={
            <Button variant="quiet" type="button" onClick={onRetryHostCatalogs}>
              Retry
            </Button>
          }
        >
          {hostCatalogErrorText}
        </InlineNotice>
      )}

      {acceptsAttachments && (
        <ImagePickerInput
          inputRef={fileInputRef}
          onFiles={(files) => attachments.ingestFiles(files, (message) => toasts.push("error", message))}
        />
      )}
    </>
  );
}
