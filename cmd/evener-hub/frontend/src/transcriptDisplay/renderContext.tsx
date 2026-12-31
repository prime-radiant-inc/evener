import type {
  EntityView,
  ThreadModel,
  TranscriptMetadataVisibility,
  TranscriptProjection,
} from "@evener/appwire-client";
import {
  configFingerprint,
  contentVectorForConfig,
  makeTranscriptDisplayConfig,
  normalizeConfig,
  type TranscriptDisplayConfigV1,
} from "@evener/appwire-client";
import {
  createContext,
  type ReactNode,
  use,
  useContext,
  useInsertionEffect,
  useLayoutEffect,
  useMemo,
  useRef,
} from "react";
import { beginDisclosureBaseline } from "../widgets/disclosure/disclosureStore";
import { EntityViewsProvider, type ObserveJobStatus } from "./entityViews";

export type TranscriptSurface = "live" | "readOnly" | "preview";

export interface TranscriptRenderContextValue {
  readonly config: TranscriptDisplayConfigV1;
  /** Advanced metadata surviving the projector's visibility pass. */
  readonly metadata: TranscriptMetadataVisibility;
  /** Descriptive alias for consumers that name the value by its producer. */
  readonly projectedMetadata: TranscriptMetadataVisibility;
  readonly surface: TranscriptSurface;
  readonly disclosureScope: string;
  readonly eligibleDisclosureIds: readonly string[];
  /** Ids only Full's open baseline adds: a quiet-yield group's members, whose
   * disclosures sit inside a group that opts out of every baseline. */
  readonly fullBaselineDisclosureIds: readonly string[];
  /** Incremented by a caller that wants the same Full view to start anew. */
  readonly fullBaselineGeneration: number;
  /** Snapshot supplied by the owning transcript; never read from threadsStore. */
  readonly thread?: ThreadModel;
  readonly sourcePaneId?: string;
}

export interface TranscriptRenderContextInput {
  config: TranscriptDisplayConfigV1;
  metadata?: TranscriptMetadataVisibility;
  projectedMetadata?: TranscriptMetadataVisibility;
  projection?: Pick<TranscriptProjection, "metadata" | "eligibleDisclosureIds">;
  surface?: TranscriptSurface;
  disclosureScope?: string;
  sessionRef?: string;
  eligibleDisclosureIds?: readonly string[];
  fullBaselineDisclosureIds?: readonly string[];
  fullBaselineGeneration?: number;
  thread?: ThreadModel;
  sourcePaneId?: string;
}

export function expandDetailsByDefault(config: TranscriptDisplayConfigV1): boolean {
  return contentVectorForConfig(config).expandByDefault;
}

/** The initial state of THINKING disclosures specifically (never a
 * content-visibility gate): the one job the "Thinking open by default"
 * switch owns, while expandDetailsByDefault keeps tool calls and system
 * rows. */
export function thinkingOpenByDefault(config: TranscriptDisplayConfigV1): boolean {
  // Keep the saved expansion preference while Reasoning is off. Compact
  // traces can still be opened explicitly by the reader.
  const vector = contentVectorForConfig(config);
  return vector.reasoning && vector.thinkingOpenByDefault;
}

export function summaryOpenByDefault(config: TranscriptDisplayConfigV1): boolean {
  return contentVectorForConfig(config).toolCalls;
}

/** Keep direct leaf renders session-isolated while a caller is still using the
 * transition default. Shared TranscriptBody callers provide their own scope. */
export function disclosureScopeForSession(
  context: TranscriptRenderContextValue,
  sessionRef: string | undefined,
): string {
  if (sessionRef === undefined || context.disclosureScope !== defaultDisclosureScope(context.surface))
    return context.disclosureScope;
  return defaultDisclosureScope(context.surface, sessionRef);
}

export function defaultDisclosureScope(surface: TranscriptSurface, sessionRef?: string): string {
  return `transcript:${surface}:${sessionRef ?? "default"}`;
}

const DEFAULT_CONFIG = makeTranscriptDisplayConfig(
  { kind: "preset", level: "activity" },
  { roundTimings: true, systemEvents: true, promptEvents: true },
);

const DEFAULT_METADATA: TranscriptMetadataVisibility = { ...DEFAULT_CONFIG.advanced };

const DEFAULT_CONTEXT: TranscriptRenderContextValue = {
  config: DEFAULT_CONFIG,
  metadata: DEFAULT_METADATA,
  projectedMetadata: DEFAULT_METADATA,
  surface: "readOnly",
  disclosureScope: defaultDisclosureScope("readOnly"),
  eligibleDisclosureIds: [],
  fullBaselineDisclosureIds: [],
  fullBaselineGeneration: 0,
  thread: undefined,
  sourcePaneId: undefined,
};

const TranscriptRenderContext = createContext<TranscriptRenderContextValue | null>(null);

function metadataFor(
  config: TranscriptDisplayConfigV1,
  metadata: TranscriptMetadataVisibility | undefined,
): TranscriptMetadataVisibility {
  return metadata === undefined ? { ...config.advanced } : { ...metadata };
}

function metadataFingerprint(metadata: TranscriptMetadataVisibility): string {
  return [
    metadata.roundTimings,
    metadata.tokenCounts,
    metadata.estimatedCost,
    metadata.systemEvents,
    metadata.promptEvents,
    metadata.hookExits,
  ]
    .map(String)
    .join("\0");
}

function eligibleDisclosureFingerprint(ids: readonly string[]): string {
  return ids.map((id) => `${id.length}:${id}`).join("\0");
}

export function createTranscriptRenderContext(input: TranscriptRenderContextInput): TranscriptRenderContextValue {
  const config = normalizeConfig(input.config);
  const metadata = metadataFor(config, input.metadata ?? input.projectedMetadata ?? input.projection?.metadata);
  const eligibleDisclosureIds = [...(input.eligibleDisclosureIds ?? input.projection?.eligibleDisclosureIds ?? [])];
  return {
    config,
    metadata,
    projectedMetadata: metadata,
    surface: input.surface ?? "readOnly",
    disclosureScope: input.disclosureScope ?? defaultDisclosureScope(input.surface ?? "readOnly", input.sessionRef),
    eligibleDisclosureIds,
    fullBaselineDisclosureIds: [...(input.fullBaselineDisclosureIds ?? [])],
    fullBaselineGeneration: input.fullBaselineGeneration ?? 0,
    thread: input.thread,
    sourcePaneId: input.sourcePaneId,
  };
}

export interface TranscriptRenderProviderProps extends Partial<Omit<TranscriptRenderContextInput, "config">> {
  children: ReactNode;
  config?: TranscriptDisplayConfigV1;
  value?: TranscriptRenderContextValue;
  /** Reports whether a disclosure baseline update awaits the commit that renders it. */
  baselinePendingRef?: { current: boolean };
  /** Requests the followup commit that renders an applied disclosure baseline. */
  onBaselineCommit?: () => void;
  /** Shared entity index supplied by the owning transcript, republished to
   * EntityRef through the dedicated entity-views provider rather than carried
   * on the render context (which EntityRef no longer reads). */
  entities?: ReadonlyMap<string, EntityView>;
  entityOwnerRef?: string;
  requestMoreDelegates?: () => void;
  observeJobStatus?: ObserveJobStatus;
}

function isFullConfig(config: TranscriptDisplayConfigV1): boolean {
  return config.content.kind === "preset" && config.content.level === "full";
}

interface BaselinePrior {
  scope: string;
  full: boolean;
  generation: number;
  eligible: string;
  openOnly: string;
}

interface BaselinePlan {
  reset: boolean;
  open: boolean;
  ids: readonly string[];
}

function planDisclosureBaseline(
  context: TranscriptRenderContextValue,
  prior: BaselinePrior | undefined,
  full: boolean,
  eligibleFingerprint: string,
  fullBaselineFingerprint: string,
  openBaselineIds: readonly string[],
): BaselinePlan | undefined {
  const sameScope = prior?.scope === context.disclosureScope;
  const enteringFull =
    full && (!sameScope || prior?.full !== true || prior.generation !== context.fullBaselineGeneration);
  if (enteringFull)
    return {
      reset: sameScope && prior?.full === true && prior.generation !== context.fullBaselineGeneration,
      open: true,
      ids: openBaselineIds,
    };
  if (
    full &&
    sameScope &&
    prior?.full === true &&
    prior.generation === context.fullBaselineGeneration &&
    (prior.eligible !== eligibleFingerprint || prior.openOnly !== fullBaselineFingerprint)
  )
    // Keep the active Full baseline's inventory current. The disclosure store
    // removes only stale pre-baseline closes; choices made after the baseline
    // remain authoritative.
    return { reset: false, open: true, ids: openBaselineIds };
  if (!full && (!sameScope || prior?.full === true || prior?.generation !== context.fullBaselineGeneration))
    return { reset: false, open: false, ids: context.eligibleDisclosureIds };
  return undefined;
}

function sameThreadRenderInputs(previous: ThreadModel | undefined, next: ThreadModel | undefined): boolean {
  if (previous === next) return true;
  if (!previous || !next) return false;
  return (
    previous.ref === next.ref &&
    previous.name === next.name &&
    previous.cwd === next.cwd &&
    previous.artifactsDir === next.artifactsDir &&
    previous.scratchDir === next.scratchDir &&
    previous.delegates === next.delegates &&
    previous.tasks?.current?.id === next.tasks?.current?.id &&
    previous.tasks?.current?.description === next.tasks?.current?.description
  );
}

/**
 * Supplies the common display state to every transcript renderer. The layout
 * provider owns the only baseline side effect: ordinary config rerenders keep
 * explicit choices intact, while entering Full (or receiving a new generation)
 * starts one open baseline for the eligible source ids.
 */
export function TranscriptRenderProvider({
  children,
  value,
  config,
  metadata,
  projectedMetadata,
  projection,
  surface,
  disclosureScope,
  sessionRef,
  eligibleDisclosureIds,
  fullBaselineDisclosureIds,
  fullBaselineGeneration,
  baselinePendingRef,
  onBaselineCommit,
  thread,
  sourcePaneId,
  entities,
  entityOwnerRef,
  requestMoreDelegates,
  observeJobStatus,
}: TranscriptRenderProviderProps) {
  const semanticConfig = normalizeConfig(config ?? DEFAULT_CONFIG);
  const semanticMetadata = metadataFor(semanticConfig, metadata ?? projectedMetadata ?? projection?.metadata);
  const semanticEligibleDisclosureIds = [...(eligibleDisclosureIds ?? projection?.eligibleDisclosureIds ?? [])];
  const semanticFullBaselineDisclosureIds = [...(fullBaselineDisclosureIds ?? [])];
  const semanticSurface = surface ?? "readOnly";
  const semanticScope = disclosureScope ?? defaultDisclosureScope(semanticSurface, sessionRef);
  const semanticGeneration = fullBaselineGeneration ?? 0;
  const semanticKey = [
    configFingerprint(semanticConfig),
    metadataFingerprint(semanticMetadata),
    eligibleDisclosureFingerprint(semanticEligibleDisclosureIds),
    eligibleDisclosureFingerprint(semanticFullBaselineDisclosureIds),
    semanticSurface,
    semanticScope,
    semanticGeneration,
    sourcePaneId,
  ].join("\0");
  const semanticContextRef = useRef<
    | {
        key: string;
        thread: ThreadModel | undefined;
        context: TranscriptRenderContextValue;
      }
    | undefined
  >(undefined);
  // biome-ignore lint/correctness/useExhaustiveDependencies: semanticKey covers semantic display values; sameThreadRenderInputs refreshes only when fields read from context.thread change
  const context = useMemo(() => {
    if (value !== undefined) return value;
    const previous = semanticContextRef.current;
    if (previous?.key === semanticKey && sameThreadRenderInputs(previous.thread, thread)) return previous.context;
    const next = createTranscriptRenderContext({
      config: semanticConfig,
      metadata: semanticMetadata,
      eligibleDisclosureIds: semanticEligibleDisclosureIds,
      fullBaselineDisclosureIds: semanticFullBaselineDisclosureIds,
      surface: semanticSurface,
      disclosureScope: semanticScope,
      fullBaselineGeneration: semanticGeneration,
      thread,
      sourcePaneId,
    });
    semanticContextRef.current = { key: semanticKey, thread, context: next };
    return next;
  }, [semanticKey, sourcePaneId, thread, value]);
  const full = isFullConfig(context.config);
  const previous = useRef<BaselinePrior | undefined>(undefined);
  const eligibleFingerprint = eligibleDisclosureFingerprint(context.eligibleDisclosureIds);
  const fullBaselineFingerprint = eligibleDisclosureFingerprint(context.fullBaselineDisclosureIds);
  // The open baseline adds the members a quiet-yield group owns; the closed
  // baseline keeps only the row inventory, so leaving Full does not shut a
  // member whose own preset opens it.
  const openBaselineIds = useMemo(
    () => [...context.eligibleDisclosureIds, ...context.fullBaselineDisclosureIds],
    [context],
  );
  const plannedBaselineRef = useRef<BaselinePlan | undefined>(undefined);
  const pendingBaselineRef = useRef(false);
  useInsertionEffect(() => {
    const plan = planDisclosureBaseline(
      context,
      previous.current,
      full,
      eligibleFingerprint,
      fullBaselineFingerprint,
      openBaselineIds,
    );
    plannedBaselineRef.current = plan;
    pendingBaselineRef.current = previous.current !== undefined && plan !== undefined;
    if (baselinePendingRef) baselinePendingRef.current = pendingBaselineRef.current;
  });

  useLayoutEffect(() => {
    const plannedBaseline = plannedBaselineRef.current;
    if (plannedBaseline) {
      // A generation change while already Full is an explicit new baseline.
      // Force the store through a closed boundary without touching choices in
      // unrelated scopes, then establish the open baseline for this scope.
      if (plannedBaseline.reset) beginDisclosureBaseline(context.disclosureScope, [], false);
      beginDisclosureBaseline(context.disclosureScope, plannedBaseline.ids, plannedBaseline.open);
    }
    previous.current = {
      scope: context.disclosureScope,
      full,
      generation: context.fullBaselineGeneration,
      eligible: eligibleFingerprint,
      openOnly: fullBaselineFingerprint,
    };
    if (plannedBaseline && pendingBaselineRef.current) onBaselineCommit?.();
  }, [
    context,
    context.disclosureScope,
    context.fullBaselineGeneration,
    eligibleFingerprint,
    fullBaselineFingerprint,
    full,
    onBaselineCommit,
  ]);

  return (
    <TranscriptRenderContext.Provider value={context}>
      <EntityViewsProvider
        entities={entities}
        ownerRef={entityOwnerRef ?? sessionRef}
        routingRef={sessionRef ?? thread?.ref}
        requestMoreDelegates={requestMoreDelegates}
        observeJobStatus={observeJobStatus}
      >
        {children}
      </EntityViewsProvider>
    </TranscriptRenderContext.Provider>
  );
}

/** Test/transition hook: returns null when a caller has not supplied a provider. */
export function useOptionalTranscriptRenderContext(): TranscriptRenderContextValue | null {
  return useContext(TranscriptRenderContext);
}

/** A row with its own display inputs need not subscribe to every thread or disclosure inventory change. */
export function useTranscriptRenderContext(supplied?: TranscriptRenderContextValue): TranscriptRenderContextValue {
  return supplied ?? use(TranscriptRenderContext) ?? DEFAULT_CONTEXT;
}
