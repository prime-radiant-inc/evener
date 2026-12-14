import { beforeEach, describe, expect, test } from "vitest";
import { consumeAuthFragment, readAuthToken, withAuthToken } from "./authToken";

const STORAGE_KEY = "evener_hub_auth_token";

beforeEach(() => {
  window.localStorage.clear();
  window.location.hash = "";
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

  test("leaves URLs alone when no token is stored", () => {
    expect(withAuthToken("/s/abc")).toBe("/s/abc");
  });
});

describe("consumeAuthFragment", () => {
  test("stores the token and returns the local next path", () => {
    window.location.hash = "#evener_auth=secret&next=%2Fsettings";
    expect(consumeAuthFragment()).toBe("/settings");
    expect(readAuthToken()).toBe("secret");
  });

  test("refuses a network-path next", () => {
    window.location.hash = "#evener_auth=secret&next=%2F%2Fevil.example";
    expect(consumeAuthFragment()).toBe("/");
    expect(readAuthToken()).toBe("secret");
  });
});
