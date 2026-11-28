// @vitest-environment node
import { describe, expect, test } from "vitest";
import { type HostDiagnostic, latestOperationFromPage, normalizeHostDiagnostic, type OperationRecord } from "./index";

const heal = {
  kind: "adopt-running-path",
  targetPath: "/Users/jesse/.local/bin/evener",
};

function operationRecord(overrides: Partial<OperationRecord> = {}): OperationRecord {
  return {
    id: "op-1",
    clientOperationId: "client-op-1",
    host: "beta",
    generation: 1,
    incarnationId: "inc-1",
    kind: "deploy",
    state: "failed",
    createdAt: "2026-09-28T08:00:00Z",
    updatedAt: "2026-09-28T08:05:00Z",
    hostRemoved: false,
    ...overrides,
  };
}

describe("normalizeHostDiagnostic", () => {
  test("a structured diagnostic carries its code, summary, detail, and heal through", () => {
    const diagnostic: HostDiagnostic = {
      code: "evener-path-mismatch",
      summary: 'host "beta" runs a different evener binary than the configured path',
      detail: "sshconn: hub restart failed: exit status 1: the running binary moved",
      heal,
    };

    expect(normalizeHostDiagnostic("a legacy message the structured field supersedes", diagnostic)).toEqual({
      code: "evener-path-mismatch",
      summary: diagnostic.summary,
      detail: diagnostic.detail,
      heal,
    });
  });

  test("a diagnostic whose detail repeats its summary keeps no technical detail", () => {
    const diagnostic: HostDiagnostic = {
      code: "deploy-disabled",
      summary: 'host "beta" is attached to a controller started with -no-deploy',
      detail: 'host "beta" is attached to a controller started with -no-deploy',
    };

    expect(normalizeHostDiagnostic(undefined, diagnostic)).toEqual({
      code: "deploy-disabled",
      summary: diagnostic.summary,
      detail: null,
      heal: null,
    });
  });

  test("a diagnostic with no heal action leaves heal null", () => {
    const diagnostic: HostDiagnostic = { code: "restart-failed", summary: 'restarting the hub on host "beta" failed' };

    expect(normalizeHostDiagnostic("ignored", diagnostic)).toEqual({
      code: "restart-failed",
      summary: diagnostic.summary,
      detail: null,
      heal: null,
    });
  });

  test("a legacy raw sshconn message splits into a clean summary and keeps the raw text as detail", () => {
    const raw =
      "sshconn: selected owner evidence missing: sshconn: hub restart failed: process did not start within 30s";

    expect(normalizeHostDiagnostic(raw)).toEqual({
      code: "unknown",
      summary: "process did not start within 30s",
      detail: raw,
      heal: null,
    });
  });

  test("a legacy command failure drops its shell prefixes from the summary and keeps the raw text", () => {
    const raw = 'command "uname -s": run failed: exit status 255: Host key verification failed.';

    expect(normalizeHostDiagnostic(raw)).toEqual({
      code: "unknown",
      summary: "Host key verification failed.",
      detail: raw,
      heal: null,
    });
  });

  test("a legacy pre-endpoint rejection strips transport wrappers without cutting meaningful colons in the cause", () => {
    const raw =
      'sshconn: ssh channel start failed: host "paradise-park" endpoint inspection: exit status 2: [hub] unexpected arguments: endpoint --json';

    expect(normalizeHostDiagnostic(raw)).toEqual({
      code: "unknown",
      summary: "[hub] unexpected arguments: endpoint --json",
      detail: raw,
      heal: null,
    });
  });

  test("a production host attach deploy unstamped refusal collapses to a concise summary and keeps full text in detail", () => {
    const raw =
      'host attach deploy failed: sshconn: deployed build is not stamped by this controller: host "flower-garden" still reports version "oldsha" after this controller deployed its build, want "newsha"; the build the host now holds was not built from this controller\'s tree — set -deploy-binary <path>';

    const normalized = normalizeHostDiagnostic(raw);
    expect(normalized).not.toBeNull();
    expect(normalized?.code).toBe("unknown");
    expect(normalized?.detail).toBe(raw);
    expect(normalized?.summary).not.toContain("host attach deploy failed");
    expect(normalized?.summary).not.toContain("sshconn:");
    expect(normalized?.summary).not.toContain("set -deploy-binary");
    expect(normalized?.summary.length).toBeLessThan(120);
  });

  test("a clean short message is already the summary and needs no disclosure", () => {
    const message = "deploy failed: the remote evener service exited with status 1 after the swap";

    expect(normalizeHostDiagnostic(message)).toEqual({
      code: "unknown",
      summary: message,
      detail: null,
      heal: null,
    });
  });

  test("no message and no diagnostic normalize to nothing", () => {
    expect(normalizeHostDiagnostic(undefined)).toBeNull();
    expect(normalizeHostDiagnostic(undefined, null)).toBeNull();
    expect(normalizeHostDiagnostic("   ")).toBeNull();
  });
});

describe("latestOperationFromPage", () => {
  test("returns the tail of an older hub's ascending page", () => {
    const first = operationRecord({ id: "op-1", state: "complete" });
    const newest = operationRecord({ id: "op-3", state: "failed" });

    expect(latestOperationFromPage([first, operationRecord({ id: "op-2" }), newest])).toBe(newest);
  });

  test("returns the sole record of a latest: true page", () => {
    const only = operationRecord({ id: "op-20", state: "failed" });

    expect(latestOperationFromPage([only])).toBe(only);
  });

  test("returns undefined for an empty page", () => {
    expect(latestOperationFromPage([])).toBeUndefined();
  });
});
