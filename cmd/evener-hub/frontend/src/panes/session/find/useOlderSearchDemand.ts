// Shared older-history paging demand loop for in-session search surfaces
// (FindBar via useFindInSession and CommandPalette's In session search).
// Both surfaces share HistoryPaging through useTranscript/useTranscriptReader:
// settling a page resolves every consumer's demand, so olderPageKey and
// olderLoading re-arm findOlder() until the caller's stop condition holds or
// history hits a permanent failure, and cancelling withdraws only that consumer.
import { useEffect } from "react";

export interface OlderSearchDemandOptions {
  active: boolean;
  settled: boolean;
  ready?: boolean;
  olderPageKey: string | null | undefined;
  olderLoading: boolean;
  olderPermanent: boolean;
  findOlder: (() => void) | undefined;
  cancelFindOlder: (() => void) | undefined;
}

export function useOlderSearchDemand({
  active,
  settled,
  ready = true,
  olderPageKey,
  olderLoading,
  olderPermanent,
  findOlder,
  cancelFindOlder,
}: OlderSearchDemandOptions): void {
  useEffect(() => {
    if (!active || !cancelFindOlder) return;
    return cancelFindOlder;
  }, [active, cancelFindOlder]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: olderPageKey and olderLoading re-arm demand after each page that settles without satisfying the caller
  useEffect(() => {
    if (!active || settled || !ready || olderPermanent || !findOlder) return;
    findOlder();
  }, [active, settled, ready, olderPageKey, olderLoading, olderPermanent, findOlder]);
}
