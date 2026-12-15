// @vitest-environment node
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import {
  HubOriginError,
  HubTransportError,
  hubRPCURL,
  isLocalHubHostname,
  parseHubOrigin,
  requireSecureHubOrigin,
} from "./hubOrigin";

type Case = {
  name: string;
  raw: string;
  origin?: string;
  rpc_url?: string;
  error?: { code: string; field: string };
};
const cases = JSON.parse(
  readFileSync(fileURLToPath(new URL("../../testdata/hubendpoint/origins.json", import.meta.url).href), "utf8"),
) as Case[];

describe("shared literal hub origin corpus", () => {
  for (const entry of cases) {
    it(entry.name, () => {
      if (entry.error) {
        let thrown: unknown;
        try {
          parseHubOrigin(entry.raw);
        } catch (error) {
          thrown = error;
        }
        expect(thrown).toBeInstanceOf(HubOriginError);
        expect(thrown).toMatchObject(entry.error);
        if (entry.raw) expect(String(thrown)).not.toContain(entry.raw);
        return;
      }
      expect(parseHubOrigin(entry.raw)).toBe(entry.origin);
      expect(hubRPCURL(entry.raw)).toBe(entry.rpc_url);
      expect(hubRPCURL(entry.origin as string)).toBe(entry.rpc_url);
    });
  }
  it("does not echo credential-bearing invalid input", () => {
    for (const input of ["https://agent:secret-value@example.test", "http://hub.test?token=secret-value"]) {
      expect(() => hubRPCURL(input)).toThrow(HubOriginError);
      try {
        hubRPCURL(input);
      } catch (error) {
        expect(String(error)).not.toContain("secret-value");
        expect(String(error)).not.toContain(input);
      }
    }
  });
});

describe("hub credential transport", () => {
  it("keeps credentials on HTTPS or a local plain-HTTP origin", () => {
    for (const origin of [
      "https://hub.example",
      "http://localhost:9180",
      "http://127.0.0.1:9180",
      "http://10.0.2.2:9180",
      "http://172.16.0.1",
      "http://192.168.1.20:9180",
      "http://169.254.10.1",
      "http://100.64.1.2:9180",
      "http://100.127.255.254",
      "http://magic-kingdom:9180",
      "http://printer.local",
      "http://hub.tailnet.ts.net",
      "http://[::1]:9180",
      "http://[fd7a:115c:a1e0::1]:9180",
      "http://[fe80::1]:9180",
      "http://[::ffff:127.0.0.1]:9180",
    ]) {
      expect(requireSecureHubOrigin(origin)).toBe(parseHubOrigin(origin));
    }
  });

  it("ignores one DNS root dot only for explicit local names", () => {
    for (const origin of [
      "http://hub.tailnet.ts.net.:9180",
      "http://printer.local.:9180",
      "http://localhost.:9180",
      "http://home.arpa:9180",
      "http://studio.home.arpa:9180",
      "http://studio.home.arpa.:9180",
      "http://192.168.1.20.:9180",
    ]) {
      expect(requireSecureHubOrigin(origin)).toBe(parseHubOrigin(origin));
    }
    let thrown: unknown;
    try {
      requireSecureHubOrigin("http://myhost.:9180");
    } catch (error) {
      thrown = error;
    }
    expect(thrown).toBeInstanceOf(HubTransportError);
    expect(isLocalHubHostname("hub.tailnet.ts.net.")).toBe(true);
    expect(isLocalHubHostname("studio.home.arpa.")).toBe(true);
    expect(isLocalHubHostname("192.168.1.20.")).toBe(true);
    expect(isLocalHubHostname("192.168.1.20")).toBe(true);
    expect(isLocalHubHostname("myhost.")).toBe(false);
  });

  it("refuses a credential on a public plain-HTTP origin", () => {
    for (const origin of [
      "http://hub.example",
      "http://8.8.8.8",
      "http://100.128.0.1",
      "http://172.32.0.1",
      "http://[2606:4700:4700::1111]",
      "http://[::ffff:8.8.8.8]",
    ]) {
      let thrown: unknown;
      try {
        requireSecureHubOrigin(origin);
      } catch (error) {
        thrown = error;
      }
      expect(thrown).toBeInstanceOf(HubTransportError);
    }
  });
});
