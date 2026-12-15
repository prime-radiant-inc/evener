// The hub's browser credential lives in origin-scoped storage, never a
// cookie: cookies ignore ports (RFC 6265), while localStorage is keyed by
// scheme/host/port, so only this hub's origin can read the token.
const STORAGE_KEY = "evener_hub_auth_token";
const FRAGMENT_KEY = "evener_auth";
const AUTH_PROBE_TIMEOUT_MS = 3000;
export const AUTH_PROBE_PATH = "/api/debug/subscriptions";

export function readAuthToken(): string {
  try {
    return window.localStorage.getItem(STORAGE_KEY) ?? "";
  } catch {
    return "";
  }
}

export function authHeaders(): Record<string, string> {
  const token = readAuthToken();
  return token ? { Authorization: `Bearer ${token}` } : {};
}

export function withAuthToken(url: string, hub: URL = new URL(window.location.href)): string {
  const token = readAuthToken();
  if (!token) return url;
  const parsed = new URL(url, hub.href);
  const httpHub = hub.protocol === "http:" || hub.protocol === "https:";
  const sameOrigin = httpHub && parsed.protocol === hub.protocol && parsed.host === hub.host;
  const wsProtocol = hub.protocol === "http:" ? "ws:" : hub.protocol === "https:" ? "wss:" : "";
  const wsOrigin = parsed.protocol === wsProtocol && parsed.host === hub.host;
  if (!sameOrigin && !wsOrigin) return url;
  parsed.searchParams.set("token", token);
  const path = `${parsed.pathname}${parsed.search}${parsed.hash}`;
  return url.startsWith("/") && !path.startsWith("//") ? path : parsed.toString();
}

export async function consumeAuthFragment(): Promise<string | null> {
  const params = new URLSearchParams(window.location.hash.slice(1));
  const token = params.get(FRAGMENT_KEY);
  if (!token) return null;
  const next = params.get("next");
  const target = next?.startsWith("/") && !next.startsWith("//") ? next : "/";
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), AUTH_PROBE_TIMEOUT_MS);
  try {
    const response = await fetch(AUTH_PROBE_PATH, {
      credentials: "same-origin",
      headers: { Authorization: `Bearer ${token}` },
      signal: controller.signal,
    });
    if (!response.ok) return target;
    window.localStorage.setItem(STORAGE_KEY, token);
  } catch {
    return null;
  } finally {
    clearTimeout(timer);
  }
  return target;
}
