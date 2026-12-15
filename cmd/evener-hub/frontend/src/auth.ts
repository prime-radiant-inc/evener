// Detects whether THIS browser is authenticated with the hub, and holds the
// copy for the "you aren't" chrome. shell/ConnectionBanner.tsx is the only
// current renderer of that copy - a quiet banner strip is the only chrome
// surface available without touching AppShell.tsx (out of scope for this
// task), so there is no separate "view" component here; this file stays
// JSX-free (auth.ts, not auth.tsx) and exports logic + copy only.
//
// hubedge.AuthGuard (cmd/evener-hub/internal/hubedge/auth_token.go) rejects
// every unauthenticated request with 401 before it reaches its normal
// handler - INCLUDING the /rpc WebSocket upgrade itself, since AuthGuard
// wraps the server's entire mux (cmd/evener-hub/web.go: `auth(...)`), not
// individual routes. That rejection happens at the plain-HTTP layer, before
// the WebSocket handshake ever completes - and browsers do not expose the
// HTTP status code of a failed WebSocket handshake to JS. A rejected
// upgrade surfaces to AppwireClient only as a generic error/close event
// (protocol/client.ts's waitForOpen), indistinguishable from "hub
// unreachable," a bad network, or any other failure.
import { AUTH_PROBE_PATH, authHeaders } from "./authToken";

export type AuthCheckResult = "authenticated" | "unauthenticated" | "unknown";

// checkAuthStatus probes /api/debug/subscriptions, a capability-gated route:
// the static SPA shell is public, so "/" would answer 200 even without a
// token. 401 means this browser has no valid capability credential. Any
// other status got past AuthGuard. A thrown fetch (network failure, hub
// unreachable) is not an auth signal either way - "unknown" leaves that case
// to the generic closed-connection UI.
//
// /api/health is deliberately NOT used: hubedge.isAuthExempt() exempts it,
// so it returns 200 unconditionally regardless of auth state.
export async function checkAuthStatus(fetchImpl: typeof fetch = fetch): Promise<AuthCheckResult> {
  let response: Response;
  try {
    response = await fetchImpl(AUTH_PROBE_PATH, {
      credentials: "same-origin",
      headers: authHeaders(),
    });
  } catch {
    return "unknown";
  }
  return response.status === 401 ? "unauthenticated" : "authenticated";
}

// The quiet, sentence-case message shown instead of a dead spinner once
// checkAuthStatus resolves "unauthenticated" - shorthand for the fuller
// instructions AuthGuard's own 401 body gives a non-JS client
// (auth_token.go: read the auth URL from the hub's startup log, or the
// token file, then visit /auth/<value>).
export const SIGN_IN_PROMPT_MESSAGE = "Open the authorization link from the hub's startup log.";
