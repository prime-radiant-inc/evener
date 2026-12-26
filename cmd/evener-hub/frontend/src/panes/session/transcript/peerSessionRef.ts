import { qualifySessionRef } from "@evener/appwire-client";

/** Qualifies a peer session target against the viewed session and suppresses
 * self-links and foreign-hub targets that the active hub cannot navigate to. */
export function navigablePeerSessionRef(rawRef: string, sessionRef: string | undefined): string | undefined {
  if (sessionRef === undefined) return rawRef;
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
