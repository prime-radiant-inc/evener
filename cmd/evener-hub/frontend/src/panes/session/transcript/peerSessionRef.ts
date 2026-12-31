import { qualifySessionRef } from "@evener/appwire-client";

/** The source a session ref names: this hub's own sessions, or the host
 * prefix before the first colon. */
function refSource(ref: string): string {
  const colon = ref.indexOf(":");
  return ref.startsWith("local:") || colon <= 0 ? "local" : ref.slice(0, colon);
}

/** Qualifies a peer session target against the viewed session and suppresses
 * self-links and targets the client cannot open. A target on the serving
 * hub's own sessions (the hub's ID prefixes the ref, as a hub bridge delivers
 * it to a host) opens as that hub's local session. A target on another
 * source opens only when that source is one the hub lists (`knownSources`,
 * its navigation manifest's source IDs): a ref a bridge prefixed with a hub
 * ID names a hub this client cannot navigate to. */
export function navigablePeerSessionRef(
  rawRef: string,
  sessionRef: string | undefined,
  servingHubId?: string,
  knownSources: readonly string[] = [],
): string | undefined {
  if (sessionRef === undefined) return rawRef;
  if (servingHubId !== undefined && rawRef.startsWith(`${servingHubId}:`)) {
    return `local:${rawRef.slice(servingHubId.length + 1)}`;
  }
  const qualified = qualifySessionRef(rawRef, sessionRef);
  if (qualified === sessionRef) return undefined;
  const target = refSource(qualified);
  if (target !== refSource(sessionRef) && !knownSources.includes(target)) return undefined;
  return qualified;
}
