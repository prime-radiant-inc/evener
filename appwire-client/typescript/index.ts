export type {
  ActivityBranchState,
  ActivityCounts,
  ActivityDelegate,
  ActivityDelegateEntry,
  ActivityDisclosureState,
  ActivityEntry,
  ActivityJob,
  ActivityNodeLike,
  ActivitySessionNode,
  ActivityShellEntry,
  ActivityTree,
  ActivityUsage,
  ActivityWorktree,
} from "./activityData";
export {
  activityDelegateDiagnostics,
  activityNodeID,
  defaultExpandedIDs,
  delegateHasActiveWork,
  isActivityFailure,
  isFailedDelegateOutcome,
  isFailedJobOutcome,
  jobCommandLabel,
  jobStatusDisplay,
  parseActivityJob,
  parseActivityTree,
  reconcileActivityState,
} from "./activityData";
export type {
  ActivityDelegateRow,
  ActivityDelegateState,
  ActivityFoldRow,
  ActivityJobRow,
  ActivityRow,
  ActivityRowBase,
  ActivityWatchRow,
} from "./activityRows";
export {
  activityDelegateState,
  buildActivityRows,
  buildWatchRows,
  delegateRowFields,
  foldRowID,
  indexActivityEntities,
  jobIsFailed,
  jobRowFields,
  shellJobState,
  watchDeliveryInstants,
  watchFacts,
  watchIsScheduled,
  watchMeta,
  watchName,
  watchRowID,
} from "./activityRows";
export type {
  AnsiByteRow,
  AnsiByteRows,
  AnsiByteState,
  AnsiColor,
  AnsiLine,
  AnsiNamedColor,
  AnsiRun,
  AnsiTailSnapshot,
} from "./ansi";
export { ANSI_BYTE_FRAGMENT_BYTES, AnsiTailBuffer, parseAnsiByteRows, parseAnsiLines } from "./ansi";
export {
  APPROVAL_DECISION_EVENT_KIND,
  type ApprovalDecision,
  approvalDecisionOf,
  approvalDecisionText,
} from "./approvalDecision";
export type {
  ArchivedList,
  ArchivedListCatalog,
  ArchivedListClient,
  ArchivedListState,
  ArchivedListStore,
} from "./archivedListStore";
export { archivedListKey, createArchivedListStore } from "./archivedListStore";
export type { AskAnswerItem, AskResolution } from "./askAnswers";
export { composeAskAnswers, refusedReplyText } from "./askAnswers";
export type {
  AskAnswerSender,
  AskAnswerState,
  AskDockPorts,
  AskDockRefState,
  AskDockState,
  AskDockStore,
  AskDockThreads,
  AskDockThreadsSnapshot,
  SendBatchOutcome,
} from "./askDock";
export { createAskDockStore, nextUnansweredKey } from "./askDock";
export type { AskUserOption, AskUserQuestion } from "./askShared";
export { answeredAskUserReply, answeredAskUserSuffix, parseAskUserQuestions } from "./askShared";
export type { AttachmentBudget, AttachmentKind, AttachmentRejection, RejectableFile } from "./attachmentLimits";
export {
  admissionRejection,
  checkAttachmentCaps,
  classifyAttachmentKind,
  fitImageDimensions,
  IMAGE_JPEG_QUALITY,
  isRasterImageMediaType,
  MAX_ATTACHMENT_BYTES,
  MAX_ATTACHMENTS,
  MAX_FILE_BYTES,
  MAX_IMAGE_BYTES,
  MAX_IMAGE_LONG_EDGE,
  MAX_IMAGE_SOURCE_BYTES,
  MAX_SOURCE_BYTES,
  MAX_SOURCE_PIXELS,
  MAX_TOTAL_ATTACHMENT_BYTES,
  MAX_TOTAL_FILE_BYTES,
  rejectionReason,
  sizeRejection,
} from "./attachmentLimits";
export type { MarkerAttachment } from "./attachmentMarkers";
export { translateAttachmentMarkers } from "./attachmentMarkers";
export type { BootGenerationAction } from "./bootGeneration";
export {
  adoptableBootGeneration,
  compareBootGeneration,
  DAEMONLESS_BOOT_GENERATION,
  liveBootGeneration,
  retiresBootGeneration,
  UNKNOWN_OWNER_BOOT_GENERATION,
} from "./bootGeneration";
export type { BuiltinMatch } from "./builtinInvocation";
export { findBuiltinArgument, matchBuiltinInvocation } from "./builtinInvocation";
export { slashCommandInvocation, visibleCatalogCommands } from "./catalogCommands";
export type {
  DiscardedDraftFields,
  DraftDiscardableFields,
  PersistedDraftFields,
} from "./checkpointedDraftEditor";
export {
  assertDraftDiscardable,
  discardCheckpointedDraft,
  persistCheckpointedDraft,
} from "./checkpointedDraftEditor";
// chunkViewBackingForTests is deliberately absent here; the white-box test hook
// is published through the non-shipped testing/reducerHooks.ts instead.
export { pendingTextJoined } from "./chunkview";
export type {
  AnyNotification,
  AppwireClientOptions,
  ConnectionState,
  SubscriberErrorInfo,
  SubscriberErrorPhase,
  TerminalReason,
} from "./client";
export {
  APPWIRE_PROTOCOL_VERSION,
  AppwireClient,
  ATTACHMENT_UPLOAD_THRESHOLD_BYTES,
  ATTACHMENT_UPLOAD_TIMEOUT_MS,
  attachmentUploadTimeoutMs,
} from "./client";
export type { AppwireClientLike, RequestPort } from "./clientLike";
export type {
  CommandCatalog,
  CommandCatalogClient,
  CommandCatalogState,
  SessionCommandCatalog,
  SessionCommandCatalogState,
} from "./commandCatalog";
export { createCommandCatalog, createSessionCommandCatalog, sessionPluginNames } from "./commandCatalog";
export type { ComposerMention, InputAttachment } from "./composerInput";
export {
  base64ByteLength,
  buildComposerInput,
  buildDehydratedComposerInput,
  buildDehydratedInput,
  buildInput,
  CLIENT_ATTACHMENT_METADATA_KEYS,
  canonicalSkillNames,
  completeSkillReferenceAt,
  estimatedInputAttachmentBytes,
  formatQuoteBlock,
  inputHasFileItems,
  inputHasImageItems,
  isSkillTokenCharacter,
  mergeDraftText,
  reconcileComposerMentions,
  sharedPrefixLength,
  sharedSuffixLength,
  stripClientAttachmentMetadata,
} from "./composerInput";
export type { ComposerComposition, RecoveredComposition } from "./composerRecovery";
export {
  mergeComposerCompositions,
  nextComposerImageMarker,
  recoverMutationComposition,
} from "./composerRecovery";
export type { CredentialLayerView, InstanceProviderGroup } from "./credentialLabels";
export {
  activeSourceLabel,
  CONNECTION_REPLACED_ERROR,
  credentialLayers,
  ENDPOINT_CHANGED_TEST_MESSAGE,
  endpointMoved,
  endpointUncheckable,
  FINGERPRINT_UNAVAILABLE_ERROR,
  FINGERPRINT_UNAVAILABLE_TEST_MESSAGE,
  filterModels,
  fingerprintUnavailable,
  fromEnvironment,
  groupByProvider,
  isEndpointConflict,
  keylessByDesign,
  MODEL_LIST_CAP,
  renameLeavesEnvironmentRow,
  safeCredentialTestMessage,
  safeCredentialTestResult,
  styleInfoText,
  unconfiguredLabel,
} from "./credentialLabels";
export type {
  DelegateDotFields,
  DelegateDotState,
  DelegateEndingFields,
  DelegateModelFields,
  DelegateTiming,
  DelegateTimingFields,
} from "./delegateDetails";
export {
  DELEGATE_QUIET_AFTER_MS,
  delegateDotState,
  delegateEndingText,
  delegateModel,
  delegateNotResumableText,
  delegatePacket,
  delegateTiming,
} from "./delegateDetails";
export {
  type DelegateSendEarlierResponse,
  type DelegateSendFooterInfo,
  type DelegateSendRawState,
  type DelegateSendResult,
  type DelegateSendStep,
  delegateSendBase,
  delegateSendEarlierLabel,
  delegateSendEarlierResponses,
  delegateSendFooter,
  delegateSendResponse,
  delegateSendSummary,
  delegateSendTarget,
  delegateSendWaitIgnoredReason,
  isDelegateSendResult,
} from "./delegateSteps";
export type { AskQuestionRef } from "./deriveAskQuestions";
export { isUserAuthoredSteer, liveAskQuestions } from "./deriveAskQuestions";
export type { DisclosureReadOptions, DisclosureState, DisclosureStore } from "./disclosure";
export { createDisclosureStore, isDisclosureOpenIn, scopedDisclosureId } from "./disclosure";
export {
  compactDuration,
  DURATION_UNIT_MS,
  type DurationUnit,
  durationParts,
  type EffectiveContextStatus,
  effectiveContextStatus,
  fileExtensionLabel,
  firstLine,
  formatBytes,
  formatCharCount,
  formatClockTime,
  formatDurationMs,
  formatElapsed,
  formatSpan,
  formatTokenCount,
  parseTimestampMs,
  parseTokenCount,
  plainQuoteLine,
  splitMandate,
  spokenDuration,
} from "./displayFormat";
export type { DocFileContent, DocFileErrorKind } from "./docContent";
// readDocFile is deliberately absent from the root: it needs a DocPort from the
// host, and a consumer that supplies one (or spies on the module) wants the
// module itself, so it is published at the "./docContent" subpath instead.
export { DOC_FILE_MAX_BYTES, DocFileError, docDownloadURL, docFileRawURL, docImageURL } from "./docContent";
export type { DiscardStoredDraftResult } from "./draftCheckpointPort";
export { canonicalJson } from "./draftCheckpointPort";
export type { DiffLineKind, EditOperation } from "./editDiff";
export {
  classifyDiffLineKinds,
  diffStats,
  editBatchDiffText,
  editDiffText,
  editOperationsOf,
  splitDiffLines,
} from "./editDiff";
export type { EntityIdMatch, EntityKind } from "./entityIds";
export { entityKindOf, findEntityIds, jobOwnerSessionId } from "./entityIds";
export type { EntityLinkScheme, EntityLinkTarget } from "./entityLinks";
export { ENTITY_LINK_SCHEMES, isEntityLinkScheme, parseEntityLink } from "./entityLinks";
export type { DelegateEntityView, EntityView, JobEntityView, OpenTarget, WatchEntityView } from "./entityView";
export { buildEntityView, entityOpenTarget, findEntityView, watchFoldKey, watchItems } from "./entityView";
export type { HarnessDiagnosticReport } from "./errors";
export {
  ClientNotReadyError,
  ConnectionClosedError,
  ErrorEndpointConflict,
  ErrorInstanceRemoveApplied,
  ErrorInstanceRenamePersisted,
  ErrorInvalidHostField,
  ErrorMarketplaceRemoveApplied,
  ErrorTranscriptHistoryFailed,
  ErrorTranscriptIndexLocked,
  ErrorTranscriptIndexRebuilding,
  ErrorUpgradeRequired,
  errorKind,
  errorText,
  friendlyErrorMessage,
  friendlyLaunchErrorMessage,
  GENERIC_ERROR_MESSAGE,
  HostMutationOutcomeError,
  HUB_UNREACHABLE_MESSAGE,
  harnessDiagnosticOf,
  hostFieldError,
  isHubLaunchError,
  isInstanceRemoveApplied,
  isInstanceRenamePersisted,
  isMethodNotFound,
  isOutlineUnsupportedError,
  isSocketDroppedError,
  isStaleCursorError,
  isTranscriptHistoryFailedError,
  isTranscriptIndexLockedError,
  isTranscriptIndexRebuildingError,
  isUpgradeRequiredError,
  mutationErrorData,
  RequestTimeoutError,
  refusedBeforeRunning,
  refusedStopAsIdle,
  StoreMessageError,
  sessionActionError,
  sessionActionHeadline,
  storeErrorText,
  WireError,
  wireRejectionPayload,
} from "./errors";
export type {
  FileMentionMatch,
  FileMentionSearchInputs,
  FileMentionSnapshot,
  FileMentionSpliceResult,
  FileMentionStore,
  FileMentionTarget,
  FileMentionToken,
} from "./fileMention";
export {
  completeFileMentionAt,
  createFileMentionStore,
  FILE_MENTION_DEBOUNCE_MS,
  FILE_MENTION_DEFAULT_LIMIT,
  FILE_MENTION_MAX_QUERY_LENGTH,
  fileMentionExtendsAt,
  formatFileMention,
  isFileMentionSuffixBoundary,
  isValidFileMentionBoundary,
  matchFileMentionPositions,
  parseFileMentionToken,
  rankFileMentions,
  scoreFileMention,
  spliceFileMention,
} from "./fileMention";
export {
  findIndexIn,
  findMatches,
  findNeedle,
  findReadable,
  type MatchPosition,
  matchPosition,
  stepMatch,
  textMatchesFind,
} from "./findInSession";
export type { ForkParent, ForkRequestClient } from "./forkRequests";
export { forkRefusedForGood, supportsForkIdempotency, UnansweredForks } from "./forkRequests";
export type { FrameworkFreeStore, StoreListener } from "./frameworkFreeStore";
export { createFrameworkFreeStore } from "./frameworkFreeStore";
export { HistoryPaging, type HistoryPagingState } from "./historyPaging";
export type { HistoryServingFacts } from "./historyServing";
export {
  historyFallback,
  historyReplacesWindow,
  historyServingFacts,
  runsWithoutDaemon,
  servedWithoutDaemon,
} from "./historyServing";
export type { NormalizedHostDiagnostic } from "./hostDiagnostic";
export {
  latestOperationFromPage,
  normalizeHostDiagnostic,
  operationShownInIncarnation,
  resolveAttachDiagnostic,
} from "./hostDiagnostic";
export type {
  EditableHostField,
  HostMutationPair,
  HostMutationPorts,
  HostMutationResult,
  HostMutations,
} from "./hostMutations";
export {
  committedMutationRow,
  createHostMutations,
  ErrorStaleEntry,
  HOST_CHANGED_MESSAGE,
  HOST_ENTRY_FIELD_ORDER,
  HOST_ENTRY_FIELD_TEXT,
  HOST_ENTRY_FIELD_WHEN_EMPTY,
  HOST_GATE_TIMEOUT_MS,
  HOST_POLL_MS,
  hostChangedSinceOpened,
  hostEntryAddress,
  rootsFromText,
  rootsToText,
} from "./hostMutations";
export type { HostDependentDiscoveryMethod } from "./hostRouting";
export { HOST_DEPENDENT_DISCOVERY_METHODS, hostRequest, isLocalHost, LOCAL_HOST, normalizeHost } from "./hostRouting";
export type { AgentNoteBody } from "./housekeepingSteps";
export { agentNoteBody, housekeepingAction, noteLeft } from "./housekeepingSteps";
export type { HubOverviewClient, HubOverviewListener, HubOverviewState, HubOverviewStore } from "./hubOverview";
export { createHubOverviewStore } from "./hubOverview";
export type {
  HubUpdateController,
  HubUpdatePorts,
  HubUpdateState,
  HubUpdateStateStore,
  RestartBaseline,
  UpdateChannel,
} from "./hubUpdate";
export {
  APPLY_TIMEOUT_MS,
  createHubUpdateController,
  INITIAL_HUB_UPDATE_STATE,
  RESTART_REQUEST_TIMEOUT_MS,
} from "./hubUpdate";
export { ImageRetry, type ImageRetryState } from "./imageRetry";
export type { ItemFailureSignals } from "./itemFailure";
export {
  displayTurnStatus,
  hasErrorText,
  hasFailureStatus,
  hasItemFailure,
  isActiveItem,
  isExitOnly,
  isInProgressStatus,
  isNonZeroExit,
  isTurnError,
} from "./itemFailure";
export type { DecodedJobOutputPage } from "./jobOutput";
export { decodeJobOutputText, forEachJobOutputScalar, jobOutputPrunedBounds, parseJobOutputPage } from "./jobOutput";
export { type JobStep, jobListSummary, jobStatusSummary, jobStopSummary } from "./jobSteps";
export {
  endReasonPhrase,
  isRecognizedWatchResult,
  type JobWatchStep,
  jobWatchEvidence,
  jobWatchOperation,
  jobWatchSummary,
  rowConditionPhrase,
  type TimerSpec,
  timerSpec,
  watchRowStateWord,
} from "./jobWatchSteps";
export type { ActionId } from "./keybindingActions";
export { ACTIONS } from "./keybindingActions";
export type { Chord, KeybindingParser, KeybindingPress, KeySequence } from "./keybindingChord";
export {
  chordDisplayKeys,
  chordsOverlap,
  formatChord,
  formatSequence,
  keyComparisonIdentity,
  modifierDisplayKey,
  parseChord,
  regexMatchesKeyValue,
  serializeChord,
  withOptionalModifier,
} from "./keybindingChord";
export type { DefaultBindingShape, DefaultChordInfo } from "./keybindingDefaults";
export {
  CHARACTER_KEY_TRIGGER_BINDING_ID,
  CHEATSHEET_SCOPE,
  DEFAULT_BINDINGS,
  defaultBindingChordsForAction,
  defaultBindingShapesForAction,
  registerDefaultBindings,
  registerDefaultBindingsForAction,
  SETTINGS_SCOPE,
} from "./keybindingDefaults";
export type { ActionDisplayRow } from "./keybindingDisplay";
export { ACTION_DISPLAY_ROWS, displayBindingFor, displayBindingsFor, isActionCustomized } from "./keybindingDisplay";
export { rebindAction, removeActionBindings, restoreDefaultBinding } from "./keybindingOverrides";
export type {
  ActionRunner,
  Binding,
  BindingInput,
  KeybindingsListener,
  KeybindingsRegistry,
  KeybindingsState,
  WhenClause,
} from "./keybindingRegistry";
export { createKeybindingsRegistry, GLOBAL_SCOPE } from "./keybindingRegistry";
export type {
  KeybindingDraftCheckpoint,
  KeybindingDraftStorage,
  KeybindingsClient,
  KeybindingsDraft,
  KeybindingsStore,
  KeybindingsStoreActions,
  KeybindingsStoreDeps,
  KeybindingsStoreFields,
  KeybindingsStoreState,
  KeybindingsSupport,
} from "./keybindingsStore";
export {
  createKeybindingsStore,
  DRAFT_RESTORE_FAILED_MESSAGE,
  decodeKeybindingDraftFields,
  discardStoredKeybindingDraft,
  fromWireOverrides,
  isReadableKeybindingDraft,
  keybindingsSupport,
} from "./keybindingsStore";
export type {
  KeybindingsPlatform,
  OverrideRule,
  ValidatedOverrides,
  ValidatedRule,
  ValidationWarning,
  ValidationWarningReason,
} from "./keybindingValidation";
export { actionDisplayLabel, currentKeybindingsPlatform, validateOverrideRules } from "./keybindingValidation";
export type {
  LaunchConfigClient,
  LaunchConfigListener,
  LaunchConfigStore,
  LaunchConfigStoreState,
  LaunchSettingsState,
} from "./launchConfig";
export { createLaunchConfigStore, LAUNCH_CHANGED_ELSEWHERE, LaunchSettings } from "./launchConfig";
export { asEnvEntries, asEnvObjects, asMcpList, asStringList, inheritedItems } from "./launchInherited";
export type { PathListAddOutcome, PathValidation } from "./launchPathListAdd";
export { validatePathListAdd } from "./launchPathListAdd";
export type { LaunchConfigLayerName, LaunchFormState, OptionGroup, PromptCompositeSpec } from "./launchSchema";
export {
  buildFormState,
  collectConfig,
  emptyChoiceLabel,
  globalDefaultHint,
  groupOptions,
  inactivePromptDependent,
  inputDefaultPlaceholder,
  isCollectionKind,
  isExactSafeInteger,
  isPromptCompositeWireField,
  listSupportsExplicitEmpty,
  matchesEnvCredentialError,
  optionSupportsLayer,
  PROMPT_COMPOSITE_SPECS,
  PROMPT_DEPENDENT_WIRE_FIELDS,
  resolvedDefaultLabel,
  resolvedEmptyChoice,
  resolvedValue,
  schemaPathKind,
} from "./launchSchema";
export type { LifecycleMachineFacts, LifecycleStateFacts } from "./lifecycle";
export {
  lifecycleMachine,
  lifecycleState,
  lifecycleStateClass,
  lifecycleStateIsFailed,
  lifecycleStateIsResting,
  lifecycleStateIsTerminal,
} from "./lifecycle";
export type { FenceToken } from "./markdownFence";
export {
  fenceLanguage,
  fenceTokenTerminated,
  isMermaidCodeToken,
  MERMAID_FENCE,
  mermaidText,
} from "./markdownFence";
export { marketplaceSourceLabel, marketplaceSourcePin, marketplaceSourceTakesRef } from "./marketplaceSourceLabel";
export {
  MEMORY_CONTEXT_EVENT_KIND,
  MEMORY_CONTEXT_LABEL,
  MEMORY_CONTEXT_SCOPES,
  MEMORY_CONTEXT_STATES,
  type MemoryContextObservation,
  type MemoryContextScope,
  type MemoryContextState,
  memoryContextEmptyText,
  memoryContextScopeLabel,
  memoryContextStateLabel,
  parseMemoryContext,
} from "./memoryContext";
export {
  type MemoryStep,
  memoryDeleteSummary,
  memoryEditSummary,
  memoryFileTarget,
  memoryMutation,
  memoryProgress,
  memoryReadSummary,
  memorySearchSummary,
  memoryWritePage,
  memoryWriteSummary,
} from "./memorySteps";
export { MERMAID_FORBID_TAGS, MERMAID_SANITIZE_CONFIG } from "./mermaidSecurity";
export type {
  CachedItemBody,
  CachedOutlineItem,
  CachedSessionHeader,
  CachedSessionMeta,
  CachedSessionOutline,
  CachedTurnScalars,
  CacheFence,
  CacheResolvedIdentity,
  CacheSourceAuthority,
  CacheWriteOutcome,
  CapabilitySource,
  HistoryState,
  ItemFile,
  ItemImage,
  ItemModel,
  ModelRetryState,
  OlderFrontier,
  OlderGap,
  OutlineCacheWrite,
  OutlineWriteMode,
  ThreadDiagnostics,
  ThreadModel,
  TurnModel,
} from "./model";
export { harnessFailedTitle, hasForeignHarness, needsHarnessReconnect, SYSTEM_PRELUDE_TURN_ID } from "./model";
export type { PickerModelRow, PickerRow } from "./modelCatalogPickerRows";
export { buildPickerRows, pickableModelRows, rowMeta, unavailableLine } from "./modelCatalogPickerRows";
export type { ModelCatalog, ModelCatalogDiagnostic, ModelCatalogEntry } from "./modelCatalogTypes";
export type { CatalogOption } from "./modelCatalogView";
export {
  capabilityLabels,
  contextWindowLabel,
  filterCatalog,
  formatCost,
  toCatalogOptions,
  withGroupHeads,
} from "./modelCatalogView";
export type { PathPickableRow, PathRow } from "./pathRows";
export { basename, buildPathRows, childrenPrefix, isDirEntry, parentOf, pickablePathRows } from "./pathRows";
export { isPlainObject, sameJsonValue } from "./plainObject";
export { RUNNING_QUIET_AFTER_MS } from "./quiet";
export { isQuietYield, QUIET_YIELD_EVENT_KIND, quietYieldCommentaryOf } from "./quietYield";
export { humanizeState, needsResponseRest } from "./railSessionState";
export type { ReadyGenerationFence } from "./readyGenerationFence";
export { createReadyGenerationFence } from "./readyGenerationFence";
export {
  EFFORT_TIERS,
  effortDefaultLabel,
  effortLabel,
  effortOptionLevels,
  effortReadout,
  FALLBACK_EFFORT_LEVELS,
  sessionEffortLevels,
} from "./reasoningEffort";
export type { AskBatch } from "./reconcileBatches";
export { reconcileBatches } from "./reconcileBatches";
export type { NotificationRoutingKey } from "./reducer";
export {
  applyNotification,
  applyOverlayEndForTranscriptHandoff,
  notificationPreservesConversation,
  notificationRoutingKey,
  notificationsPastRead,
  notificationTargetsThread,
  notificationTouchesTranscript,
  pendingProjectionKey,
  refreshHeldRows,
  resolvePendingEscalation,
} from "./reducer";
export {
  type RetryEligibility,
  type RetryEligibilityDenialReason,
  type RetryEligibilityInput,
  type RetryEligibilityReason,
  retryEligibility,
} from "./retryEligibility";
export type {
  PluginPreviewLoadState,
  PluginPreviewReadArgs,
  ScopedHostReadInputs,
  ScopedHostReadSnapshot,
  ScopedHostReadStore,
  ScopedReadState,
} from "./scopedHostRead";
export {
  createScopedHostReadStore,
  pluginPreviewReadInputs,
  SCOPED_HOST_READ_DEBOUNCE_MS,
} from "./scopedHostRead";
export type { GroupedSearch, GroupedSearchRow } from "./searchGrouping";
export { countSearchMatches, groupSearchResults } from "./searchGrouping";
export type { SendQueueAvailability, SendQueueAvailabilityInput } from "./sendQueueAvailability";
export { deriveSendQueueAvailability } from "./sendQueueAvailability";
export type {
  SendQueueAction,
  SendQueueDecision,
  SendQueueGateInput,
  SendQueuePolicy,
  SendQueueReason,
  SendQueueRecovery,
} from "./sendQueueGate";
export { BROWSER_SEND_QUEUE_POLICY, NATIVE_SEND_QUEUE_POLICY, sendQueueGate } from "./sendQueueGate";
export type { QuietState } from "./sessionActivity";
export { decodeActivityRead, isStuck, QUIET_AFTER_MS, quietState, STUCK_AFTER_MS } from "./sessionActivity";
export {
  type DelegateLineage,
  projectSessionActivity,
  resolveDelegateParents,
  type SessionActivityPresentation,
} from "./sessionActivityPresentation";
export type {
  SessionActivityClient,
  SessionActivityClock,
  SessionActivityCollection,
  SessionActivityCollectionState,
  SessionActivityReadState,
  SessionActivitySnapshot,
} from "./sessionActivityStore";
export { isValidActivityTimestamp, SessionActivityStore } from "./sessionActivityStore";
export type { AttentionClass, AttentionFacts } from "./sessionAttention";
export { approvalWaiting, attentionNeedsYou, attentionState, normalizeWireState } from "./sessionAttention";
export { isActionUnavailable, isThreadNotFound } from "./sessionErrors";
export type { SessionHost } from "./sessionFacts";
export { accessFacts, hostIdOf, loadedPluginNames, sessionHosts, sessionToolNames } from "./sessionFacts";
export { isStandInTitle, sessionTitle } from "./sessionTitle";
export type { SettingsHubGeneration } from "./settingsHubGeneration";
export { createSettingsHubGeneration } from "./settingsHubGeneration";
export { canReadSharedNotes, canWriteSharedNotes } from "./sharedNotesAvailability";
export type {
  SlashEmbedding,
  SlashMatchEvaluation,
  SlashMenuItem,
  SlashSpliceResult,
  SlashToken,
} from "./slashCompletion";
export {
  evaluateSlashLabel,
  filterSlashMenuItems,
  mergeSlashCommands,
  parseSlashToken,
  spliceSlashCommand,
} from "./slashCompletion";
export { harnessSupportsPluginSelection, harnessUsesEvenerModels } from "./spawnHarnessModels";
export type { PluginSelectionState } from "./spawnPluginSelectionState";
export {
  pluginSelectionFromOverrides,
  pluginSelectionIssues,
  reconcilePluginSelection,
  selectAllPlugins,
  selectedPluginNames,
  selectNoPlugins,
  setPluginSelected,
  withPluginSelection,
} from "./spawnPluginSelectionState";
export type { AdvancedFieldValue, AdvancedValues, ChipScalars } from "./spawnSchema";
export { collectAdvancedOverrides, perLaunchEvenerOptions, resolveScalars } from "./spawnSchema";
export type { DelegateWaitFields, DelegateWaitOptions, StableDelegateState } from "./stableDelegate";
export {
  delegateStatedIntent,
  delegateWaitText,
  delegateWorkText,
  stableDelegateDisplayStatus,
} from "./stableDelegate";
export {
  isAgentSteer,
  isParentSteer,
  isSuppressedSteeringKind,
  type LabelledSteeringKind,
  labelledSteeringKind,
  STEERING_KIND_LABELS,
  steeringLabel,
} from "./steeringLabels";
export {
  decodeNotificationEntities,
  escapeNotificationEntities,
  hasFailedNotification,
  isNotificationRemnant,
  isValidTranscriptRef,
  type NotificationOutcome,
  type NotificationTone,
  type ParsedNotification,
  parseSteeringNotifications,
  qualifySessionRef,
  type SteeringFragment,
  steeringNotificationFragments,
  stripSystemReminder,
} from "./steeringNotifications";
export { BINARY_PAYLOAD_HEADER, composeStepWords, type StepWords } from "./stepWords";
export type { SteerRoute, SubmitRoute } from "./submitRouting";
export {
  canDrainQueue,
  canSteer,
  decideSteerRoute,
  decideSubmitRoute,
  isQueueParked,
  isSessionResting,
  isTurnActive,
  NO_ACTIVE_TURN,
  QUEUE_EMPTY,
  QUEUE_UNAVAILABLE,
  SEND_UNAVAILABLE,
  type SessionControlName,
  type SessionControls,
  SHUT_DOWN_STATUSES,
  STEER_UNAVAILABLE,
  STOP_UNAVAILABLE,
  sessionControls,
  TURN_RUNNING,
} from "./submitRouting";
export { isHighSurrogate, isLowSurrogate } from "./surrogates";
export { ERROR_EVENT_KIND, echoesTurnError, isErrorEvent, systemEventWords } from "./systemEventCopy";
export type { TaskCounts, TaskRow, TaskStatus, TaskStatusValue } from "./taskListData";
export { isKnownTaskStatus, parseTaskListData, taskAggregateLabel, taskSettledCount } from "./taskListData";
export type { TaskGroups } from "./taskListGroups";
export { groupTasks } from "./taskListGroups";
export {
  freshNotes,
  type MutationTouch,
  mutationRows,
  SUMMARY_MARK,
  type TaskListStep,
  type TouchedRow,
  taskLabel,
  taskMutationRecap,
  taskMutationSummary,
} from "./taskListStep";
export { absoluteTime, relativeTime } from "./taskListTime";
export type {
  PanelLoadFailure,
  TasksFetchResult,
  TasksListRead,
  TasksPanelEntry,
  TasksPanelListener,
  TasksPanelNotifications,
  TasksPanelState,
  TasksPanelStore,
} from "./taskPanelState";
export {
  applyTasksFetchResult,
  classifyTasksRejection,
  classifyTasksResponse,
  createTasksPanelStore,
  EMPTY_TASKS_PANEL_ENTRY,
  panelLoadFailure,
} from "./taskPanelState";
export type {
  AttachmentMarkerRange,
  ImageMarkerRange,
  TextEdit,
  TextEditWithUnknownCursor,
  TextSplice,
} from "./textareaMarkers";
export {
  adoptedMarkerRanges,
  attachmentMarkerKey,
  attachmentMarkerPattern,
  attachmentMarkerRanges,
  imageMarkerNumbersOf,
  insertMarker,
  markerNumbersOf,
  markerPattern,
  markerRanges,
  markerRemovalSplice,
  markerText,
  parseAttachmentMarkerKey,
  reconcileMarkerRanges,
  stripMarker,
  stripMarkerAt,
  validMarkerRanges,
} from "./textareaMarkers";
export type {
  ThreadSubscriptionClient,
  ThreadSubscriptionLease,
  ThreadSubscriptionMetadata,
  ThreadSubscriptionReadParams,
} from "./threadSubscription";
export { acquireThreadSubscription, retireThreadSubscriptions, wireThreadSubscriptions } from "./threadSubscription";
export type { SessionTokens, TokenPair, UsageSummary } from "./threadUsage";
export { sessionTokens, threadUsageSummary, tokenUnitLabel, turnUsageTokens } from "./threadUsage";
export {
  capitalized,
  clip,
  clipJobID,
  formatByteCount,
  formatToolDuration,
  intentDisposition,
  intentTextOf,
  leftoverArgs,
  lineCount,
  parseArgs,
  parseJSONObject,
  rawArgumentsText,
  statedIntentOf,
  str,
  TOOL_BODY_MAX_CHARS,
  tailFold,
  tailFoldNote,
  tailSlice,
  trailingBracketFooter,
} from "./toolCallText";
export {
  backgroundJobIdOf,
  backgroundReceiptOf,
  type CodeCallEvidence,
  codeCallCounts,
  codeCallEvidence,
  codeCallSucceeded,
  liveCodeCallRaw,
  OUTLINE_COMMAND_OUTPUT_LIMIT,
  paintedJSONText,
  prettyJSON,
  type ShellOutput,
  shellOutput,
  skillContext,
  toolJSONResult,
  webFetchResult,
} from "./toolEvidence";
export {
  applyPatchSummary,
  askUserSummary,
  delegateSummary,
  editFileSummary,
  fallbackToolSummary,
  filePathArg,
  filePathOf,
  globSummary,
  grepSummary,
  listDirSummary,
  mcpToolParts,
  readFileSummary,
  shellCommand,
  shellSummary,
  skillDocPath,
  skillName,
  stripRedundantCd,
  type ToolFamily,
  type ToolStep,
  type ToolSummaryContext,
  taskListChanges,
  toolExitCode,
  toolFamily,
  toolStepProgress,
  toolStepSummary,
  toolStepWords,
  useSkillSummary,
  webFetchByteCount,
  webFetchSummary,
  webSearchResultLines,
  webSearchSummary,
  words,
  writeFileSummary,
} from "./toolSummaries";
export type {
  CachedSessionRecord,
  CurrentTranscriptAdmission,
} from "./transcriptCache";
export {
  cachedSessionRecord,
  currentTranscriptState,
  decodeCurrentTranscriptState,
  decodeTranscriptItem,
  encodeTranscriptItem,
  threadModelFromCache,
  threadModelFromCurrentState,
} from "./transcriptCache";
export {
  chunkFrames,
  chunkKey,
  TRANSCRIPT_CACHE_MAX_CHUNK_BYTES,
  utf8Length,
} from "./transcriptCacheFrames";
export type {
  AppliedOutlineWrite,
  BodyWritePlan,
  BodyWritePlanInput,
  EvictionBody,
  EvictionPlan,
  EvictionPlanInput,
  EvictionSession,
  OutlineWritePlan,
  OutlineWritePlanInput,
  TranscriptOutlineRow,
  TranscriptTurnRow,
} from "./transcriptCachePlanners";
export {
  compareOutlineRows,
  isCompleteChat,
  isExpiredSession,
  isTranscriptChat,
  outlineRow,
  planBodyWrite,
  planEviction,
  planOutlineWrite,
  positionKey,
  transcriptCacheFence,
  transcriptCacheKey,
  transcriptFenceHolds,
  turnRow,
} from "./transcriptCachePlanners";
// TranscriptDisplayConfig (an unused alias of TranscriptDisplayConfigV1) is
// deliberately absent: the root publishes the wire type of that name from
// types.gen, which it would shadow.
export type {
  ContentLevel,
  ContentSelection,
  ContentVector,
  EffectiveConfigSources,
  HookExitDetail,
  HubTranscriptDisplayDefault,
  LegacyPreferenceKey,
  LegacyPreferenceValues,
  TranscriptDisplayAdvancedV1,
  TranscriptDisplayCategory,
  TranscriptDisplayConfigV1,
  TranscriptViewportClass,
  ViewportClass,
  VisibleCategoryInventory,
} from "./transcriptDisplayConfig";
export {
  accessibleConfigSummary,
  advancedEnabledCount,
  CONTENT_LEVELS,
  configFingerprint,
  configSummary,
  contentSummary,
  contentVectorForConfig,
  customContentForSelection,
  decodeLocalConfig,
  encodeLocalConfig,
  fromWireConfig,
  fromWireDefault,
  fromWireDefaults,
  HOOK_EXIT_DETAILS,
  hidesThinkingTraces,
  LEGACY_PREF_KEYS,
  legacyConfigFromValues,
  makeTranscriptDisplayConfig,
  normalizeConfig,
  normalizeContent,
  resolveEffectiveConfig,
  shippedConfig,
  shippedDefault,
  shippedDefaults,
  shippedDesktopConfig,
  shippedMobileConfig,
  toWireConfig,
  toWireDefault,
  toWireDefaults,
  visibleCategoryInventory,
} from "./transcriptDisplayConfig";
export type {
  HubDefaultsByLayout,
  TranscriptDisplayChange,
  TranscriptDisplayClient,
  TranscriptDisplayStore,
  TranscriptDisplayStoreActions,
  TranscriptDisplayStoreDeps,
  TranscriptDisplayStoreFields,
  TranscriptDisplayStoreState,
  TranscriptDisplaySupport,
  TranscriptDraft,
  TranscriptDraftCheckpoint,
  TranscriptDraftStorage,
} from "./transcriptDisplayStore";
export {
  acknowledgesConfig,
  createTranscriptDisplayStore,
  fromWireChange,
  transcriptDisplaySupport,
} from "./transcriptDisplayStore";
export {
  applyHistoryReadFailure,
  applyReadModel,
  applyReadResponse,
  collectAuthoritativeMutationIds,
  comparePositions,
  frontierFromCursor,
  hydrateThread,
  ITEM_OMISSION_TOLERANT_FIELDS,
  invalidateHistory,
  issueLatestWindowRead,
  mergeHistory,
  mergeOlderItemPage,
  mergeSavedViewPage,
  mergeTailTurns,
  mergeTranscriptItemVersioned,
  mergeTranscriptReaderWindow,
  mergeTranscriptTurnVersioned,
  olderFrontierOf,
  olderHistoryExhausted,
  olderPageBefore,
  oldestConnectedPosition,
  prependOlderTurns,
  pruneBackgroundHistoryBodies,
  readDisposition,
  readWindowBounds,
  refuseOlderCursor,
  withDisplay,
  withHeldWaitingInput,
  withOlderFrontier,
  withoutEphemeralFlushRows,
} from "./transcriptHistory";
export {
  copyItemTextPresence,
  imageSessionRouteForSession,
  isToolCallItemId,
  isToolResultItemId,
  itemIsIdentityOnly,
  itemTextPresence,
  joinedReasoningParagraphs,
  markItemIdentityOnly,
  markItemTextOmitted,
  wireItemToModel,
} from "./transcriptItems";
export type {
  ProjectedAnchor,
  ProjectedEntry,
  ProjectedTurn,
  TranscriptMetadataVisibility,
  TranscriptProjection,
  TranscriptProjector,
} from "./transcriptProjector";
export {
  ACTION_SUMMARY_UNAVAILABLE,
  createTranscriptProjector,
  entryDisplayKey,
  htmlDisplayID,
  isLiveCurrentReasoning,
  PROMPT_EVENT_KINDS,
  projectThread,
} from "./transcriptProjector";
export {
  findSessionsSummary,
  readTranscriptEnvelope,
  readTranscriptSummary,
  type TranscriptEnvelope,
  type TranscriptStep,
  turns,
} from "./transcriptSteps";
export type {
  CachedSessionHistory,
  CachedSessionItem,
  CurrentTranscriptFields,
  CurrentTranscriptState,
} from "./transcriptValidators";
export { isRecord } from "./transcriptValidators";
export type { WebSocketLike } from "./transport";
export { rpcURLFromLocation } from "./transport";
export {
  isLatestRetryTurn,
  latestTurnId,
  type RetryTurnThread,
  TURN_CONTINUATION_TEXT,
} from "./turnContinuation";
export type { OlderItemPageMerge, TurnHistoryFoldDetail, TurnHistoryMergeResult } from "./turnHistoryMerge";
export {
  itemIdentityMatches,
  mergeOlderItemPageWithFolds,
  mergeTurnHistory,
  mergeTurnHistoryWithFolds,
} from "./turnHistoryMerge";
export type * from "./types.gen";
export {
  HOST_REQUEST_METHODS,
  METHOD_NAMES,
  NOTIFICATION_NAMES,
  STEERING_KINDS,
  THREAD_ITEM_EVENT_KINDS,
} from "./types.gen";
export { foldWarningParams, joinWarningParts } from "./warningFold";
export type { WarningWords } from "./warnings";
export {
  attentionWarningNotice,
  isInformationalWarning,
  WarningCodeContextBudget,
  WarningCodeDelegateAttentionRestore,
  WarningCodeMCPReconnected,
  WarningCodePluginCompatibility,
  warningWords,
} from "./warnings";
export { hasWarningText } from "./warningText";
export {
  filterSummaryPhrase,
  type WatchTriggerPhrases,
  watchEventLabel,
  watchTriggerPhrases,
} from "./watchConditionPhrase";
export type { ConditionSpec, JsonObject, WatchDisplayState, WatchRow, WatchSummary } from "./watchRows";
export {
  asJsonObject,
  boolField,
  conditionSpec,
  foldWatchSummaries,
  humanizeInterval,
  humanizeSeconds,
  normalizeRow,
  numField,
  parseConditionText,
  sourceLabel,
  strArrayField,
  strField,
  watchDisplayState,
} from "./watchRows";
export {
  watchArmedLabel,
  watchCadenceLabel,
  watchDurationLabel,
  watchGloss,
  watchNextFireLabel,
  watchTitle,
} from "./watchText";
export { type WorktreeStep, worktreeMessage, worktreeSummary } from "./worktreeSteps";
