// The mutation state layer, published as
// `@evener/appwire-client/state/mutation`: the durable record shapes both
// apps' outboxes store, the provenance rule their projections ask, the
// discovery half of the outbox itself over a storage port, the dispatcher
// that turns a stored record into one attempt at a time with no blind
// replay, the pure reconciliation that turns durable records plus a live
// model into the rows a composer's queue renders, and the pending-turns
// projection store built on that reconciliation. The storage adapter and
// every React binding stay in the apps — this subpath is what a record IS,
// how waiting work gets noticed, what may be done about it, how it
// reconciles, and what a host's own store of them tracks, not where any of
// it lives.

export type { MutationCommit, MutationCommitFeed } from "./commitFeed";
export { wireMutationCommitFeed } from "./commitFeed";
export type { ComposerVerb } from "./composerMethods";
export { COMPOSER_METHODS, composerVerb, DIRECT_FALLBACK_METHODS, PENDING_TURN_METHODS } from "./composerMethods";
export type { HydrationErrorKind, MutationDispatchClientLookup, MutationDispatcherOptions } from "./dispatcher";
export {
  HydrationError,
  isUnansweredStop,
  MutationDispatcher,
  RETRY_SAFE_MUTATION_METHODS,
  unansweredStopsHoldingUnsent,
  validConsumedClientMutationIds,
} from "./dispatcher";
export type {
  MutationClientLookup,
  MutationDiscoveryReason,
  MutationLifecycleTarget,
  MutationOutboxChannel,
  MutationOutboxOptions,
  MutationOutboxStorage,
  MutationStopBarrier,
  MutationStopCapture,
  MutationTargetScan,
  MutationVisibilityTarget,
} from "./outbox";
export { isClientReady, MutationOutbox } from "./outbox";
export type { PendingMethod, PendingSend, PendingTurnEntry, PendingTurnState } from "./pendingEntries";
export {
  commandMarkers,
  deliveredSourceIds,
  filePlaceholder,
  imagePlaceholder,
  normalizeText,
  outboxRecordPreview,
  ownPendingSend,
  ownPendingTurnInput,
  parseImagePlaceholder,
  pendingEntryPreview,
  queueEntryAt,
  queueEntryPreviewText,
  reconcilePendingEntries,
  recordedInputLineage,
  reflectedMutationIds,
  settledSourceIds,
  skillMarkers,
  truncateForDisplay,
} from "./pendingEntries";
export type {
  ConsumedQueueEntry,
  PendingMessage,
  PendingMessageFile,
  PendingMessageImage,
  PendingMessageState,
  PendingMessagesInput,
  PendingPreviewAttachment,
} from "./pendingMessages";
export { projectPendingMessages, transcriptMutationIds } from "./pendingMessages";
export type {
  PendingTurnsDraftPort,
  PendingTurnsState,
  PendingTurnsStore,
  PendingTurnsStoreDeps,
  PendingTurnsThreadsPort,
  SubmittedDraft,
} from "./pendingTurns";
export {
  awaitingFirstFrameSend,
  blockedEntries,
  blockedEntriesIncludingDisplayed,
  canceledEntries,
  createPendingTurnsStore,
  outboxEntriesByState,
  recoveryEntries,
} from "./pendingTurns";
export type {
  MutationPersistencePort,
  MutationPersistenceSnapshot,
  MutationProjectionFence,
  MutationProjectionRefresh,
} from "./projection";
export { createMutationProjectionFence, replaceTargetRecords } from "./projection";
export type { MutationProjectionWorkTracker } from "./projectionWork";
export { createMutationProjectionWorkTracker } from "./projectionWork";
export type {
  MutationRetryCapture,
  QueuedMessageStorage,
  WebQueuedMessageStorage,
} from "./queuedMessages";
export {
  canEditQueuedMessage,
  canRemoveQueuedMessage,
  matchesQueuedMessageSnapshot,
  neverLeftClient,
} from "./queuedMessages";
export type {
  ClientIdentity,
  ClientIdentityStorage,
  MutationAttachmentRef,
  MutationIntent,
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationOutboxState,
  MutationRecord,
  MutationRecoveryKind,
  MutationRecoveryRecord,
} from "./records";
export {
  acceptedRecord,
  carriesOptimisticInput,
  createClientIdentity,
  effectiveWireId,
  retainsAcceptedCopy,
  settlementRetiresRecovery,
} from "./records";
export type { SecureRandomSource } from "./secureUUID";
export { createSecureUUID } from "./secureUUID";
export { appliedMutationIdentities, notificationMutationIdentities } from "./settledIdentities";
export type { MutationSubmissionCommitted, MutationSubmissionOptions } from "./submission";
export { createSubmissionRunner, submitWithPendingTracking } from "./submission";
