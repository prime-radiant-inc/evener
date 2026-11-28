// hostDiagnostic.ts is the client-side half of the host diagnostic contract
// (remote-deploy design §5.1): the hub classifies host failures into a
// HostDiagnostic, and this module turns either that structured value or a
// legacy raw error message into the one shape every host surface renders.
// A summary never carries transport or shell prefixes; the verbatim raw text
// survives as detail, folded behind the surface's Technical details control.
import type { HostDiagnostic, HostHealAction, OperationRecord } from "./types.gen";

export interface NormalizedHostDiagnostic {
  code: string;
  summary: string;
  detail: string | null;
  heal: HostHealAction | null;
}

/** Prefixes an internal error picks up crossing Go package and shell
 * boundaries. They are transport jargon, never prose a reader needs. */
const TRANSPORT_MARKER = /sshconn:|run failed:|exit status \d+/i;
const TRANSPORT_PREFIX = /^(?:sshconn:|run failed:|exit status \d+:)\s*/i;

/** leadingPrefixSegments counts how many `scope: ` wrappers lead the text.
 * Two or more is the stacked-prefix shape of a raw internal error, distinct
 * from a sentence that happens to carry one colon. */
function leadingPrefixSegments(text: string): number {
  let rest = text.trimStart();
  let count = 0;
  while (count < 8) {
    const match = /^[^\s:][^:]{0,80}:\s+/.exec(rest);
    if (match === null) break;
    rest = rest.slice(match[0].length);
    count += 1;
  }
  return count;
}

function looksLikeRawError(message: string): boolean {
  return TRANSPORT_MARKER.test(message) || leadingPrefixSegments(message) >= 2;
}

/** legacySummary derives a one-line summary from a raw error: strip the
 * transport prefixes, then keep the final clause, which is where the actual
 * cause sits once the wrappers are gone. */
function legacySummary(message: string): string {
  let text = message.replace(/\s+/g, " ").trim();
  for (;;) {
    const next = text.replace(TRANSPORT_PREFIX, "");
    if (next === text) break;
    text = next.trimStart();
  }
  const clauses = text.split(/:\s+/);
  const tail = clauses[clauses.length - 1]?.trim() ?? "";
  if (tail !== "") text = tail;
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
    return {
      code: diagnostic.code,
      summary: diagnostic.summary,
      detail:
        diagnostic.detail !== undefined && diagnostic.detail !== "" && diagnostic.detail !== diagnostic.summary
          ? diagnostic.detail
          : null,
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

/** latestOperationFromPage reads the newest record off an operations page.
 * `latest: true` answers a single record; an older hub ignores the flag and
 * answers the ascending page, whose last entry is the newest record. */
export function latestOperationFromPage(operations: readonly OperationRecord[]): OperationRecord | undefined {
  return operations.at(-1);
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
