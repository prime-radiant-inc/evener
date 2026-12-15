import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { consumeAuthFragment, readAuthToken, withAuthToken } from "./authToken";

const STORAGE_KEY = "evener_hub_auth_token";

beforeEach(() => {
  window.localStorage.clear();
  window.location.hash = "";
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 200 })));
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("withAuthToken", () => {
  test("adds the origin-scoped token to same-origin hub URLs", () => {
    window.localStorage.setItem(STORAGE_KEY, "secret");
    expect(withAuthToken("/s/abc")).toBe("/s/abc?token=secret");
    expect(withAuthToken(`${window.location.origin}/s/abc`)).toBe(`${window.location.origin}/s/abc?token=secret`);
  });

  test("never forwards the token to a non-hub origin", () => {
    window.localStorage.setItem(STORAGE_KEY, "secret");
    const url = "https://hub.example.test/s/abc";
    expect(withAuthToken(url)).toBe(url);
  });

  test("never forwards the token to a sibling non-hub path on the same hostname", () => {
    window.localStorage.setItem(STORAGE_KEY, "secret");
    const otherPort = new URL(window.location.href);
    otherPort.port = String(Number(otherPort.port || "80") + 1);
    const url = `${otherPort.origin}/some/other/app`;
    expect(withAuthToken(url)).toBe(url);
  });

  test("treats a same-origin non-hub path as inside the hub origin", () => {
    window.localStorage.setItem(STORAGE_KEY, "secret");
    const url = `${window.location.origin}/some/other/app`;
    expect(withAuthToken(url)).toBe(`${url}?token=secret`);
  });

  test("allows the same HTTPS origin", () => {
    window.localStorage.setItem(STORAGE_KEY, "secret");
    const hub = new URL("https://hub.example.test/");
    expect(withAuthToken("https://hub.example.test/s/abc", hub)).toBe("https://hub.example.test/s/abc?token=secret");
  });

  test("refuses a mismatched HTTP(S) scheme on the hub origin", () => {
    window.localStorage.setItem(STORAGE_KEY, "secret");
    const httpHub = new URL("http://hub.example.test:9180/");
    expect(withAuthToken("https://hub.example.test:9180/s/abc", httpHub)).toBe("https://hub.example.test:9180/s/abc");
    const httpsHub = new URL("https://hub.example.test/");
    expect(withAuthToken("http://hub.example.test/s/abc", httpsHub)).toBe("http://hub.example.test/s/abc");
  });

  test("allows only the WebSocket scheme paired with the hub's HTTP(S) scheme", () => {
    window.localStorage.setItem(STORAGE_KEY, "secret");
    const httpHub = new URL("http://hub.example.test:9180/");
    expect(withAuthToken("ws://hub.example.test:9180/rpc", httpHub)).toBe(
      "ws://hub.example.test:9180/rpc?token=secret",
    );
    expect(withAuthToken("wss://hub.example.test:9180/rpc", httpHub)).toBe("wss://hub.example.test:9180/rpc");
    const httpsHub = new URL("https://hub.example.test/");
    expect(withAuthToken("wss://hub.example.test/rpc", httpsHub)).toBe("wss://hub.example.test/rpc?token=secret");
    expect(withAuthToken("ws://hub.example.test/rpc", httpsHub)).toBe("ws://hub.example.test/rpc");
  });

  test("keeps the hub authority when a network-path reference's pathname starts with //", () => {
    window.localStorage.setItem(STORAGE_KEY, "secret");
    const hub = new URL("https://hub.example.test/");
    const result = withAuthToken("//hub.example.test//evil.example/x", hub);
    const parsed = new URL(result, hub);
    expect(parsed.origin).toBe("https://hub.example.test");
    expect(parsed.searchParams.get("token")).toBe("secret");
  });

  test("refuses non-HTTP(S) schemes", () => {
    window.localStorage.setItem(STORAGE_KEY, "secret");
    const hub = new URL("https://hub.example.test/");
    for (const url of ["ftp://hub.example.test/x", "file:///etc/passwd", "javascript:alert(1)"]) {
      expect(withAuthToken(url, hub)).toBe(url);
    }
    const fileHub = new URL("file:///tmp/");
    expect(withAuthToken("file:///etc/passwd", fileHub)).toBe("file:///etc/passwd");
  });

  test("leaves URLs alone when no token is stored", () => {
    expect(withAuthToken("/s/abc")).toBe("/s/abc");
  });
});

describe("consumeAuthFragment", () => {
  test("stores the token and returns the local next path", async () => {
    window.location.hash = "#evener_auth=secret&next=%2Fsettings";
    expect(await consumeAuthFragment()).toBe("/settings");
    expect(readAuthToken()).toBe("secret");
  });

  test.each([401, 502, 503])("keeps an existing session when the candidate fails validation (%i)", async (status) => {
    window.localStorage.setItem(STORAGE_KEY, "existing");
    const fetchImpl = vi.fn().mockResolvedValue(new Response(null, { status }));
    vi.stubGlobal("fetch", fetchImpl);
    window.location.hash = "#evener_auth=candidate&next=%2Fsettings";
    expect(await consumeAuthFragment()).toBe("/settings");
    expect(readAuthToken()).toBe("existing");
    expect(fetchImpl).toHaveBeenCalledWith(
      "/api/debug/subscriptions",
      expect.objectContaining({
        credentials: "same-origin",
        headers: { Authorization: "Bearer candidate" },
      }),
    );
  });

  test("replaces an existing session when the candidate validates", async () => {
    window.localStorage.setItem(STORAGE_KEY, "existing");
    window.location.hash = "#evener_auth=candidate&next=%2Fsettings";
    expect(await consumeAuthFragment()).toBe("/settings");
    expect(readAuthToken()).toBe("candidate");
  });

  test("refuses a network-path next", async () => {
    window.location.hash = "#evener_auth=secret&next=%2F%2Fevil.example";
    expect(await consumeAuthFragment()).toBe("/");
    expect(readAuthToken()).toBe("secret");
  });

  test("mounts with the existing session when validation times out", async () => {
    vi.useFakeTimers();
    window.localStorage.setItem(STORAGE_KEY, "existing");
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (_url: string, init?: RequestInit) =>
          new Promise<Response>((_resolve, reject) => {
            init?.signal?.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")));
          }),
      ),
    );
    window.location.hash = "#evener_auth=candidate&next=%2Fsettings";
    let settled = false;
    const result = consumeAuthFragment().then((value) => {
      settled = true;
      return value;
    });
    await vi.advanceTimersByTimeAsync(3000);
    expect(settled).toBe(true);
    expect(await result).toBeNull();
    expect(readAuthToken()).toBe("existing");
  });
});
