import { qualifySessionRef } from "@evener/appwire-client";

/** Qualifies a peer session target against the viewed session and suppresses
 * self-links and foreign-hub targets that the active hub cannot navigate to.
 * A target on the serving hub's own sessions (the hub's ID prefixes the ref,
 * as a hub bridge delivers it) opens as that hub's local session. */
export function navigablePeerSessionRef(
  rawRef: string,
  sessionRef: string | undefined,
  servingHubId?: string,
): string | undefined {
  if (sessionRef === undefined) return rawRef;
  if (servingHubId !== undefined && rawRef.startsWith(`${servingHubId}:`)) {
    return `local:${rawRef.slice(servingHubId.length + 1)}`;
  }
  const qualified = qualifySessionRef(rawRef, sessionRef);
  if (qualified === sessionRef) return undefined;
  if (!sessionRef.startsWith("local:")) {
    const sessionColon = sessionRef.indexOf(":");
    if (sessionColon > 0) {
      const targetColon = qualified.indexOf(":");
      const targetSource = targetColon > 0 ? qualified.slice(0, targetColon) : undefined;
      if (targetSource !== sessionRef.slice(0, sessionColon)) return undefined;
    }
  }
  return qualified;
}
