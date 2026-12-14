// The hub's browser credential lives in origin-scoped storage, never a
// cookie: RFC 6265 scopes cookies by host, not port, so a co-located origin
// would receive a cookie. localStorage is keyed by scheme/host/port, so only
// this hub's own origin can read the token.
const STORAGE_KEY = "evener_hub_auth_token";
const FRAGMENT_KEY = "evener_auth";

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

// withAuthToken adds the capability token to a same-origin URL. Use it for
// subresource and WebSocket URLs, which cannot carry an Authorization header.
export function withAuthToken(url: string): string {
  const token = readAuthToken();
  if (!token) return url;
  const parsed = new URL(url, window.location.href);
  if (parsed.host !== window.location.host) return url;
  parsed.searchParams.set("token", token);
  return url.startsWith("/") ? `${parsed.pathname}${parsed.search}${parsed.hash}` : parsed.toString();
}

// consumeAuthFragment moves the token delivered by /auth into origin-scoped
// storage and returns the local path to open. The fragment never reaches the
// server or another origin.
export function consumeAuthFragment(): string | null {
  const params = new URLSearchParams(window.location.hash.slice(1));
  const token = params.get(FRAGMENT_KEY);
  if (!token) return null;
  try {
    window.localStorage.setItem(STORAGE_KEY, token);
  } catch {
    return null;
  }
  const next = params.get("next");
  return next?.startsWith("/") && !next.startsWith("//") ? next : "/";
}
