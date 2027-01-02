// startThread is the canonical launch seam: it starts a real session over
// AppWire "thread/start" and returns the created thread's ref.
import type {
  AppwireClientLike,
  ComposerMention,
  HarnessMissing,
  LaunchConfigLayer,
  ThreadStartParams,
} from "@evener/appwire-client";
import {
  buildComposerInput,
  errorKind,
  friendlyLaunchErrorMessage,
  isSocketDroppedError,
  mutationErrorData,
  RequestTimeoutError,
  WireError,
} from "@evener/appwire-client";
import { hydrateInputAttachmentsForWire, type WebInputAttachment } from "../../stores/attachmentHydration";
import type { InputAttachment } from "../../stores/threads";
import { isWebHref } from "../../widgets/webHref";
import { mergeAccessModeSandbox } from "./accessMode";

export interface SpawnRequest {
  cwd: string; // required (ThreadStartParams.cwd)
  prompt: string; // RAW, untrimmed - floor §1.12 (bar the marker translation startThread applies)
  // Staged bytes may still be Blobs here; startThread hydrates them into the
  // wire's base64 at the boundary, after the caps have been checked.
  attachments?: (InputAttachment | WebInputAttachment)[];
  skillNames?: readonly string[];
  commandNames?: readonly string[];
  mentions?: readonly ComposerMention[];
  harness?: string;
  // ACP harness config option choices, as advertised by evener/harness/options.
  // They ride thread/start as configOptions; the harness ignores unknown ids.
  harnessConfigOptions?: { configId: string; value: string }[];
  modelProvider?: string; // evener-model harness: "<provider>/<model>" split -> provider half
  model?: string; // model id (bare id for a non-evener harness - floor §1.4)
  reasoningEffort?: string; // wire camelCase - floor §1.11
  // branch is DISPLAY-ONLY (floor §1.7): the branch chip shows the resolved
  // HEAD ref, but typed AppWire launch params have nowhere to carry it.
  // Accepted here so callers can pass the form value uniformly; startThread
  // never sends it.
  branch?: string;
  accessMode?: string; // merged -> launchOverrides.sandbox unless schema set it (floor §1.8)
  launchOverrides?: LaunchConfigLayer;
  // Explicit launch source id (Component 06a). "local" is the default and is
  // OMITTED from the wire so a local spawn stays byte-identical to before the
  // host picker existed; any other value names the host/source to target.
  source?: string;
  // Start the session as a Manager. A start-time property carried by
  // ThreadStartParams.manager; false is OMITTED from the wire so an ordinary
  // launch stays byte-identical to before this control existed.
  manager?: boolean;
  // Limit that Manager to its own Evener project. Only meaningful beside
  // manager: true; false is omitted from the wire.
  projectManager?: boolean;
  clientMutationId?: string;
}

type SpawnComposition = Pick<
  SpawnRequest,
  "prompt" | "attachments" | "skillNames" | "commandNames" | "mentions" | "clientMutationId"
>;

/** What a start request carries beside the message itself. */
export type SpawnLaunch = Omit<SpawnRequest, keyof SpawnComposition>;

export function splitSpawnRequest(req: SpawnRequest): { composition: SpawnComposition; launch: SpawnLaunch } {
  const { prompt, attachments, skillNames, commandNames, mentions, clientMutationId, ...launch } = req;
  return { composition: { prompt, attachments, skillNames, commandNames, mentions, clientMutationId }, launch };
}

export interface SpawnResult {
  ref: string;
}

function threadStartMeta(req: SpawnRequest): Omit<ThreadStartParams, "input" | "clientMutationId"> {
  const meta: Omit<ThreadStartParams, "input" | "clientMutationId"> = { cwd: req.cwd };
  if (req.harness) meta.harness = req.harness;
  if (req.harnessConfigOptions?.length) meta.configOptions = req.harnessConfigOptions;
  if (req.modelProvider) meta.modelProvider = req.modelProvider;
  if (req.model) meta.model = req.model;
  if (req.reasoningEffort) meta.reasoningEffort = req.reasoningEffort;
  const launchOverrides = mergeAccessModeSandbox(req.launchOverrides, req.accessMode ?? "");
  if (launchOverrides) meta.launchOverrides = launchOverrides;
  if (req.source && req.source !== "local") meta.source = req.source;
  if (req.manager) {
    meta.manager = true;
    if (req.projectManager) meta.projectManager = true;
  }
  return meta;
}

function hashAttachmentData(data: string): string {
  let h1 = 0x811c9dc5;
  let h2 = 5381;
  for (let i = 0; i < data.length; i += 1) {
    const code = data.charCodeAt(i);
    h1 = Math.imul(h1 ^ code, 0x01000193);
    h2 = (Math.imul(h2, 33) ^ code) | 0;
  }
  return `${data.length}:${(h1 >>> 0).toString(16)}-${(h2 >>> 0).toString(16)}`;
}

// Lightweight fingerprint covering every field sent on thread/start without
// calling buildComposerInput twice or retaining base64 image payloads in state.
export function spawnRequestFingerprint(req: SpawnRequest): string {
  // File mentions are editing-only identity: the prompt text already says
  // everything a start can send, so including them here would mint a fresh
  // mutation id when the user turns the same prose into a pill, and a retry
  // could then start a second thread.
  const wireMentions = req.mentions?.filter((item) => item.kind !== "file");
  return JSON.stringify({
    ...threadStartMeta(req),
    prompt: req.prompt,
    attachments: req.attachments?.length
      ? req.attachments.map((item) => ({
          marker: item.marker,
          kind: item.kind ?? "image",
          mediaType: item.mediaType,
          ...(item.name !== undefined ? { name: item.name } : {}),
          ...(item.size !== undefined ? { size: item.size } : {}),
          // The content hash names the bytes without retaining them: a Blob has
          // no hash until it is read, and re-reading the same bytes must not
          // mint a second start.
          contentSha: item.contentSha ?? (item.data === undefined ? undefined : hashAttachmentData(item.data)),
        }))
      : undefined,
    skillNames: req.skillNames?.length ? req.skillNames : undefined,
    commandNames: req.commandNames?.length ? req.commandNames : undefined,
    // File mentions are editing-only identity: the prompt text already says
    // everything a start can send, so including them here would mint a fresh
    // mutation id when the user turns the same prose into a pill and a retry
    // could then start a second thread.
    mentions: wireMentions?.length ? wireMentions : undefined,
  });
}

// buildComposerInput assembles the optional RAW text item and image items,
// translating composer attachment markers at the wire boundary.
export function buildThreadStartParams(req: SpawnRequest): ThreadStartParams {
  return {
    ...threadStartMeta(req),
    input: buildComposerInput(
      req.prompt,
      req.attachments as InputAttachment[],
      req.skillNames,
      req.commandNames,
      req.mentions,
    ),
  };
}

// The ref is thread.evener.ref VERBATIM - the qualified "<source>:<threadId>"
// form (e.g. "local:abc123"), NOT the legacy server's "local:"-stripped bare
// id (floor §1.14 describes that legacy routing). The SPA
// routes and reads every session by this qualified ref: thread/read resolves
// it through appwire.ParseRef, which REQUIRES the ":" separator (appwire/
// refs.go; cmd/evener-hub/internal/appsource/registry.go SourceForRef), so a
// stripped bare id is rejected outright. Every other shipped session-open path
// uses the same verbatim ref (Rail.tsx:177 node.session.ref;
// SessionActionsMenu.tsx resp.thread.evener.ref for fork children). Stripping
// here would open a dead-on-arrival session pane.
export async function startThread(client: AppwireClientLike, req: SpawnRequest): Promise<SpawnResult> {
  // The staged bytes come back as Blobs on the web; the wire takes base64, and
  // the caps are checked before any Blob is read.
  const hydrated =
    req.attachments === undefined || req.attachments.length === 0
      ? undefined
      : await hydrateInputAttachmentsForWire(req.attachments as WebInputAttachment[]);
  const params = buildThreadStartParams({ ...req, ...(hydrated === undefined ? {} : { attachments: hydrated }) });
  if (req.clientMutationId) params.clientMutationId = req.clientMutationId;
  const resp = await client.request("thread/start", params);
  return { ref: resp.thread.evener.ref };
}

export type StartFailureKind =
  | "failed"
  | "uncertain-timeout"
  | "uncertain-disconnected"
  | "uncertain-partial"
  | "uncertain";

export interface StartFailureContext {
  startDispatched: boolean;
  retryablePendingStart: boolean;
  // An earlier press under this key ended without saying whether it made the
  // session.
  retriesUncertainStart?: boolean;
}

export interface StartFailureOutcome {
  kind: StartFailureKind;
  clearPendingStart: boolean;
  retryable: boolean;
}

// Separates confirmed pre-spawn refusals (and pre-dispatch failures) from
// post-dispatch failures whose outcome is uncertain because the hub detaches
// thread/start after admission and may still have created the session.
export function classifyStartFailure(err: unknown, context: StartFailureContext): StartFailureOutcome {
  if (!context.startDispatched) {
    return { kind: "failed", clearPendingStart: false, retryable: false };
  }
  const data = mutationErrorData(err);
  // A hub that could not reach the host speaks only for this press: it says
  // nothing about an earlier one the host may have carried out.
  const leavesEarlierPressInDoubt =
    context.retriesUncertainStart === true && err instanceof WireError && err.evenerErrorInfo === "sessionUnavailable";
  if ((data?.mutationOutcome === "notAccepted" && !leavesEarlierPressInDoubt) || data?.retryDisposition === "blocked") {
    return { kind: "failed", clearPendingStart: true, retryable: false };
  }
  if (errorKind(err) === "hub-unreachable") {
    return { kind: "failed", clearPendingStart: false, retryable: false };
  }
  if (err instanceof RequestTimeoutError) {
    return { kind: "uncertain-timeout", clearPendingStart: false, retryable: context.retryablePendingStart };
  }
  if (isSocketDroppedError(err)) {
    return { kind: "uncertain-disconnected", clearPendingStart: false, retryable: context.retryablePendingStart };
  }
  if (!context.retryablePendingStart) {
    return { kind: "failed", clearPendingStart: false, retryable: false };
  }
  return {
    kind: err instanceof WireError ? "uncertain-partial" : "uncertain",
    clearPendingStart: false,
    retryable: true,
  };
}

const RETRY_CHECK_GUIDANCE = "Press Start again to check and open it without creating a duplicate.";
const MANUAL_CHECK_GUIDANCE = "Check the session list before starting again.";

// harnessMissing reads the typed missing fact a harness launch refusal carries
// (appwire.HarnessMissingErrorData: the absent program and the vendor source
// that installs it). Only an http(s) pointer is offered: a host could otherwise
// name any scheme, and this text reaches the person as an address to visit.
function harnessMissing(error: unknown): HarnessMissing | undefined {
  if (!(error instanceof WireError) || !error.data || typeof error.data !== "object") return undefined;
  const data = error.data as Record<string, unknown>;
  if (typeof data.program !== "string" || data.program === "") return undefined;
  const install = typeof data.install === "string" ? data.install : undefined;
  return isWebHref(install) ? { program: data.program, install } : { program: data.program };
}

export function withMissingDetail(message: string, error: unknown): string {
  const missing = harnessMissing(error);
  if (!missing) return message;
  const detail = missing.install
    ? ` Install ${missing.program} from ${missing.install}.`
    : ` Install ${missing.program}.`;
  return `${message}${/[.!?]$/.test(message) ? "" : "."}${detail}`;
}

export function formatStartFailureToast(outcome: StartFailureOutcome, err: unknown): string {
  const guidance = outcome.retryable ? RETRY_CHECK_GUIDANCE : MANUAL_CHECK_GUIDANCE;
  switch (outcome.kind) {
    case "failed":
      return withMissingDetail(`Start failed: ${friendlyLaunchErrorMessage(err)}`, err);
    case "uncertain-timeout":
      return `Session start timed out, but it may still have started. ${guidance}`;
    case "uncertain-disconnected":
      return `Connection lost while starting the session; it may still have started. ${guidance}`;
    case "uncertain-partial": {
      const detail = friendlyLaunchErrorMessage(err);
      const separator = /[.!?]$/.test(detail) ? " " : ". ";
      return withMissingDetail(
        `Start did not finish: ${detail}${separator}Press Start again to retry without creating a duplicate.`,
        err,
      );
    }
    case "uncertain":
      return `Could not confirm whether the session started. ${RETRY_CHECK_GUIDANCE}`;
  }
}
