// hostDiagnostic.ts is the client-side half of the host diagnostic contract:
// the hub classifies host failures into a HostDiagnostic, and this module turns
// either that structured value or a legacy raw error message into the one shape
// every host surface renders.
// A summary never carries transport or shell prefixes; the verbatim raw text
// survives as detail, folded behind the surface's Technical details control.
import { parseTimestampMs } from "./displayFormat";
import { lifecycleStateClass } from "./lifecycle";
import type { HostDiagnostic, HostEntry, HostHealAction, HostRow, OperationRecord } from "./types.gen";

export interface NormalizedHostDiagnostic {
  code: string;
  summary: string;
  detail: string | null;
  heal: HostHealAction | null;
}

/** Prefixes an internal error picks up crossing Go package and shell
 * boundaries. They are transport jargon, never prose a reader needs. */
const TRANSPORT_MARKER = /sshconn:|run failed:|exit status \d+/i;
const WRAPPER_PREFIX =
  /^(?:host attach refused:|host attach deploy failed:|sshconn:|run failed:|ssh channel start failed:|ssh authentication failed:|deployed build is not stamped by this controller:|remote hub endpoint migration required:|run target cannot serve a hub:|exit status \d+:|command\s+"(?:\\.|[^"\\])*":|host\s+"(?:\\.|[^"\\])*"\s+(?:endpoint inspection|start bridge|initialize|preflight|launch-check|deploy|restart|attach|command\s+"(?:\\.|[^"\\])*"):|selected owner evidence missing:|different selected owner:|hub restart failed:|hub deploy failed:|deploy failed:|preflight exited:)\s*/i;
const EMBEDDED_TRANSPORT_SUFFIX = /:\s*(?:run failed:|exit status \d+|command\s+"(?:\\.|[^"\\])*":)/i;

/** leadingWrapperPrefixes counts consecutive recognized transport/wrapper
 * prefixes leading the text. Two or more is the stacked-prefix shape of a raw
 * internal error, distinct from prose or RPC messages that carry meaningful colons. */
function leadingWrapperPrefixes(text: string): number {
  let rest = text.trimStart();
  let count = 0;
  while (count < 8) {
    const next = rest.replace(WRAPPER_PREFIX, "");
    if (next === rest) break;
    rest = next.trimStart();
    count += 1;
  }
  return count;
}

function looksLikeRawError(message: string): boolean {
  return TRANSPORT_MARKER.test(message) || leadingWrapperPrefixes(message) >= 2;
}

/** legacySummary derives a one-line summary from a raw error: keep the first
 * line and strip recognized transport wrappers while retaining the full cause
 * (including meaningful colons such as `[hub] unexpected arguments: ...`). */
function legacySummary(message: string): string {
  const firstLine = message.split(/\r?\n/, 1)[0] ?? "";
  if (/deployed build is not stamped by this controller:/i.test(firstLine)) {
    return "The deployed build did not match the expected controller revision.";
  }
  let text = firstLine.replace(/\s+/g, " ").trim();
  // Hub-side RPC wrappers (such as `remote hub unavailable: <host>: ` or
  // `host "<name>": `) sit outside `sshconn:`; jump past the last `sshconn:`
  // marker so the wrapper never eclipses the real SSH or config cause.
  const lastSshconn = [...text.matchAll(/sshconn:\s*/gi)].at(-1);
  if (lastSshconn !== undefined) {
    text = text.slice(lastSshconn.index + lastSshconn[0].length).trimStart();
  }
  for (;;) {
    const next = text.replace(WRAPPER_PREFIX, "");
    if (next === text) break;
    text = next.trimStart();
  }
  const embedded = EMBEDDED_TRANSPORT_SUFFIX.exec(text);
  if (embedded !== null) {
    const step = text.slice(0, embedded.index).trim();
    if (step !== "") {
      text = /\bfailed\b|does not exist|cannot\b/i.test(step) ? step : `${step} failed`;
    }
  }
  return text === "" ? "Host operation failed." : text;
}

/** normalizeHostDiagnostic is the one normalization every host surface calls.
 * A structured diagnostic wins outright; detail is kept only when it adds
 * something beyond the summary. With no diagnostic (an older controller hub or
 * a legacy persisted record), a raw internal message is split into a clean
 * summary plus its verbatim detail, while an already-clean message passes
 * through with nothing folded. */
export function normalizeHostDiagnostic(
  message: string | undefined,
  diagnostic?: HostDiagnostic | null,
): NormalizedHostDiagnostic | null {
  if (diagnostic !== undefined && diagnostic !== null) {
    const detail =
      diagnostic.detail !== undefined && diagnostic.detail !== "" && diagnostic.detail !== diagnostic.summary
        ? diagnostic.detail
        : null;
    return {
      code: diagnostic.code,
      summary: diagnostic.summary,
      detail,
      heal: diagnostic.heal ?? null,
    };
  }
  const raw = message?.trim() ?? "";
  if (raw === "") return null;
  if (!looksLikeRawError(raw)) {
    return { code: "unknown", summary: raw, detail: null, heal: null };
  }
  return { code: "unknown", summary: legacySummary(raw), detail: message ?? raw, heal: null };
}

/** resolveAttachDiagnostic picks the diagnostic to show for a detached host
 * when an explicit Connect attempt may also have just failed. With no active
 * Connect error it returns the row's own diagnostic. With a Connect error it
 * prefers the row's structured diagnostic when that diagnostic describes the
 * same failure (its detail or summary matches the Connect refusal, or the row's
 * structured diagnostic updated after Connect began), and otherwise normalizes
 * the fresh Connect refusal so a stale row error never masks a new failure. */
export function resolveAttachDiagnostic(
  row: { lastAttachError?: string; lastAttachDiagnostic?: HostDiagnostic | null },
  connectError?: string | null,
  previousRowDiagnostic?: HostDiagnostic | null,
): NormalizedHostDiagnostic | null {
  const rowDiag = normalizeHostDiagnostic(row.lastAttachError, row.lastAttachDiagnostic);
  const rawConnect = connectError?.trim() ?? "";
  if (rawConnect === "") return rowDiag;
  const rowDiagnosticChanged =
    previousRowDiagnostic !== undefined &&
    row.lastAttachDiagnostic !== undefined &&
    row.lastAttachDiagnostic !== null &&
    (row.lastAttachDiagnostic.summary !== previousRowDiagnostic?.summary ||
      row.lastAttachDiagnostic.detail !== previousRowDiagnostic?.detail);
  const rowMatchesConnect =
    rowDiag !== null &&
    ((rowDiag.detail !== null && (rowDiag.detail === rawConnect || rawConnect.includes(rowDiag.detail))) ||
      rowDiag.summary === rawConnect ||
      rowDiagnosticChanged);
  if (rowMatchesConnect) return rowDiag;
  return normalizeHostDiagnostic(connectError ?? undefined);
}

function operationNewerForLegacyPage(candidate: OperationRecord, best: OperationRecord): boolean {
  const candActive = lifecycleStateClass("hostOperation", candidate.state) === "active";
  const bestActive = lifecycleStateClass("hostOperation", best.state) === "active";
  if (candActive !== bestActive) return candActive;
  const candUpdated = parseTimestampMs(candidate.updatedAt) ?? Number.NEGATIVE_INFINITY;
  const bestUpdated = parseTimestampMs(best.updatedAt) ?? Number.NEGATIVE_INFINITY;
  if (candUpdated !== bestUpdated) return candUpdated > bestUpdated;
  return candidate.id > best.id;
}

/** latestOperationFromPage reads the newest record off an operations page.
 * A single-record page (the response to `latest: true` on a current hub) is
 * returned as-is. On an older hub that ignores `latest` and returns an
 * ascending multi-record page up to the 200-record cap, genuinely active
 * (`pending`/`running`) records take priority over non-active ones, and
 * otherwise the newest `updatedAt` wins with `id` breaking ties. */
export function latestOperationFromPage(operations: readonly OperationRecord[]): OperationRecord | undefined {
  let best = operations[0];
  if (best === undefined) return undefined;
  for (let i = 1; i < operations.length; i += 1) {
    const candidate = operations[i];
    if (candidate !== undefined && operationNewerForLegacyPage(candidate, best)) {
      best = candidate;
    }
  }
  return best;
}

/** operationShownInIncarnation applies the directional generation/incarnation
 * display rule shared by web and native host views: an older generation belongs
 * to a previous incarnation, at the same generation a differing incarnation id
 * does too, a newer generation stays while the row catches up, and an omitted
 * pair (seeded by a call that just ran) renders. */
export function operationShownInIncarnation(
  operation: { generation?: number; incarnationId?: string },
  row: { generation: number; incarnationId: string },
): boolean {
  if (operation.generation !== undefined && operation.generation < row.generation) return false;
  if (
    operation.generation === row.generation &&
    operation.incarnationId !== undefined &&
    operation.incarnationId !== row.incarnationId
  ) {
    return false;
  }
  return true;
}

/** hostEntryWithEvenerPath builds a full HostEntry from a live HostRow with
 * only `evenerPath` replaced, so the adopt-running-path heal never blanks
 * user, key, config, address, or roots on web or mobile. */
export function hostEntryWithEvenerPath(row: HostRow, targetPath: string): HostEntry {
  return {
    address: row.address ?? "",
    user: row.user ?? "",
    keyPath: row.keyPath ?? "",
    evenerPath: targetPath,
    configPath: row.configPath ?? "",
    addr: row.addr ?? "",
    roots: row.roots ?? [],
  };
}
