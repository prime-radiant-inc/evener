// @vitest-environment node
import { describe, expect, test } from "vitest";
import {
  type HostDiagnostic,
  type HostRow,
  hostEntryWithEvenerPath,
  latestOperationFromPage,
  normalizeHostDiagnostic,
  type OperationRecord,
  resolveAttachDiagnostic,
} from "./index";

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
  test("a structured diagnostic carries its code, summary, and detail through", () => {
    const diagnostic: HostDiagnostic = {
      code: "evener-path-mismatch",
      summary: 'host "beta" runs a different evener binary than the configured path',
      detail: "sshconn: hub restart failed: exit status 1: the running binary moved",
    };

    expect(normalizeHostDiagnostic("a legacy message the structured field supersedes", diagnostic)).toEqual({
      code: "evener-path-mismatch",
      summary: diagnostic.summary,
      detail: diagnostic.detail,
      heal: null,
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

  test("a diagnostic with no detail leaves detail null", () => {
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

  test("a remoteHubUnavailable-wrapped preflight command host-key refusal keeps the host-key cause inline", () => {
    const raw =
      'remote hub unavailable: flower-garden: sshconn: ssh channel start failed: host "flower-garden" command "uname -s": run failed: exit status 255: Host key verification failed.';

    const normalized = normalizeHostDiagnostic(raw);
    expect(normalized).not.toBeNull();
    expect(normalized?.detail).toBe(raw);
    expect(normalized?.summary).toBe("Host key verification failed.");
  });

  test("a Go %q-escaped shell command wrapper with escaped quotes strips cleanly to the SSH failure reason", () => {
    const raw = `refreshing host "beta"'s facts failed: sshconn: ssh channel start failed: host "beta" command "case \\"\${HOME-}\${XDG_STATE_HOME-}\${XDG_CONFIG_HOME-}\\" in *'\\n'*) exit 1 ;; esac; printf '%s\\\\n' \\"HOME=\${HOME-}\\" \\"XDG_STATE_HOME=\${XDG_STATE_HOME-}\\" \\"XDG_CONFIG_HOME=\${XDG_CONFIG_HOME-}\\"": run failed: exit status 255: Connection closed by remote host`;

    expect(normalizeHostDiagnostic(raw)).toEqual({
      code: "unknown",
      summary: "Connection closed by remote host",
      detail: raw,
      heal: null,
    });
  });

  test("a remoteHubUnavailable-wrapped SSH host-key refusal keeps the host-key cause inline", () => {
    const raw =
      'remote hub unavailable: flower-garden: sshconn: ssh channel start failed: host "flower-garden" preflight: exit status 255: Host key verification failed.';

    const normalized = normalizeHostDiagnostic(raw);
    expect(normalized).not.toBeNull();
    expect(normalized?.detail).toBe(raw);
    expect(normalized?.summary).toBe("Host key verification failed.");
  });

  test("a plan invalid evener_path refusal keeps the executable path reason inline", () => {
    const raw =
      'host "m5max": sshconn: run target cannot serve a hub: host "m5max" evener_path "/usr/local/bin/evener-dev" names "evener-dev", the development tooling binary (cmd/evener-dev), which does not provide the hub command and has no launch-check, so it can never serve a hub; configure the evener binary';

    const normalized = normalizeHostDiagnostic(raw);
    expect(normalized).not.toBeNull();
    expect(normalized?.detail).toBe(raw);
    expect(normalized?.summary).toContain("/usr/local/bin/evener-dev");
    expect(normalized?.summary).not.toContain("sshconn:");
    expect(normalized?.summary).not.toBe('host "m5max" failed');
  });

  test("a raw attach deploy push failure drops deploy/transport wrappers and raw stderr from the summary", () => {
    const raw =
      'host attach deploy failed: sshconn: deploy failed: host "m5max" push /Users/jesse/.local/bin/evener: run failed: exit status 1: mv: /Users/jesse/.local/bin/evener: permission denied';

    const normalized = normalizeHostDiagnostic(raw);
    expect(normalized).not.toBeNull();
    expect(normalized?.code).toBe("unknown");
    expect(normalized?.detail).toBe(raw);
    expect(normalized?.summary).toContain("push /Users/jesse/.local/bin/evener");
    expect(normalized?.summary).not.toContain("host attach deploy failed");
    expect(normalized?.summary).not.toContain("sshconn:");
    expect(normalized?.summary).not.toContain("deploy failed:");
    expect(normalized?.summary).not.toContain("run failed:");
    expect(normalized?.summary).not.toContain("exit status 1");
    expect(normalized?.summary).not.toContain("permission denied");
  });

  test("a legacy journal deploy installer failure keeps the step concise and folds exit status and stderr", () => {
    const raw =
      'sshconn: deploy failed: host "m5max" installer (snapshot): exit status 22: curl: (22) The requested URL returned error: 404';

    const normalized = normalizeHostDiagnostic(raw);
    expect(normalized).not.toBeNull();
    expect(normalized?.detail).toBe(raw);
    expect(normalized?.summary).toContain("installer (snapshot)");
    expect(normalized?.summary).not.toContain("deploy failed:");
    expect(normalized?.summary).not.toContain("exit status 22");
    expect(normalized?.summary).not.toContain("curl:");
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

  test("colon-delimited messages without recognized transport prefixes keep their meaningful colons intact", () => {
    const raw =
      "host \"beta\"'s hub predates the deploy pipeline's running probe: remote host does not implement evener/host/running (evener/host/running answered: rpc error -32601: method not found: evener/host/running)";

    const normalized = normalizeHostDiagnostic(raw);
    expect(normalized).not.toBeNull();
    expect(normalized?.summary).not.toBe("evener/host/running)");
    expect(normalized?.summary).toContain("predates the deploy pipeline's running probe");
  });

  test("stacked recognized wrapper prefixes without sshconn still strip cleanly and preserve raw detail", () => {
    const raw = "host attach refused: ssh authentication failed: Permission denied (publickey)";

    expect(normalizeHostDiagnostic(raw)).toEqual({
      code: "unknown",
      summary: "Permission denied (publickey)",
      detail: raw,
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
  test("returns the tail of an older hub's ascending page when timestamps tie", () => {
    const first = operationRecord({ id: "op-1", state: "complete" });
    const newest = operationRecord({ id: "op-3", state: "failed" });

    expect(latestOperationFromPage([first, operationRecord({ id: "op-2" }), newest])).toBe(newest);
  });

  test("on a legacy multi-record page, selects a parent Restart that settled after a higher-ID child install", () => {
    const parentRestart = operationRecord({
      id: "00000000000000000001",
      kind: "restart",
      state: "failed",
      updatedAt: "2026-11-28T08:06:00Z",
    });
    const childInstall = operationRecord({
      id: "00000000000000000002",
      kind: "deploy",
      state: "complete",
      updatedAt: "2026-11-28T08:05:00Z",
    });

    expect(latestOperationFromPage([parentRestart, childInstall])).toBe(parentRestart);
  });

  test("on a legacy multi-record page, keeps an active in-flight operation ahead of a later-updated settled record", () => {
    const activeParent = operationRecord({
      id: "00000000000000000001",
      kind: "restart",
      state: "running",
      updatedAt: "2026-11-28T08:04:00Z",
    });
    const settledChild = operationRecord({
      id: "00000000000000000002",
      kind: "deploy",
      state: "complete",
      updatedAt: "2026-11-28T08:05:00Z",
    });

    expect(latestOperationFromPage([activeParent, settledChild])).toBe(activeParent);
  });

  test("returns the sole record of a latest: true page", () => {
    const only = operationRecord({ id: "op-20", state: "failed" });

    expect(latestOperationFromPage([only])).toBe(only);
  });

  test("returns undefined for an empty page", () => {
    expect(latestOperationFromPage([])).toBeUndefined();
  });
});

describe("resolveAttachDiagnostic", () => {
  test("prefers the refreshed row's structured diagnostic when it matches the Connect refusal", () => {
    const rawDetail = 'sshconn: deployed build is not stamped by this controller: version "old", want "new"';
    const rowDiag: HostDiagnostic = {
      code: "deploy-failed",
      summary: "deployed build did not match the expected revision",
      detail: rawDetail,
    };
    const resolved = resolveAttachDiagnostic(
      { lastAttachError: rowDiag.summary, lastAttachDiagnostic: rowDiag },
      `host attach deploy failed: ${rawDetail}`,
      null,
    );
    expect(resolved).toEqual({
      code: "deploy-failed",
      summary: rowDiag.summary,
      detail: rawDetail,
      heal: null,
    });
  });

  test("surfaces a fresh Connect refusal when the row only carries an older unrelated attach error", () => {
    const oldDiag: HostDiagnostic = {
      code: "ssh-host-key",
      summary: "old host key error",
      detail: "sshconn: run failed: Host key verification failed.",
    };
    const resolved = resolveAttachDiagnostic(
      { lastAttachError: oldDiag.summary, lastAttachDiagnostic: oldDiag },
      "request timed out",
      oldDiag,
    );
    expect(resolved).toEqual({
      code: "unknown",
      summary: "request timed out",
      detail: null,
      heal: null,
    });
  });

  test("prefers a newly updated row diagnostic even when the RPC error was remapped to a transport summary", () => {
    const oldDiag: HostDiagnostic = {
      code: "unknown",
      summary: "old error",
      detail: "old detail",
    };
    const freshDiag: HostDiagnostic = {
      code: "ssh-host-key",
      summary: "host key verification failed",
      detail: "sshconn: run failed: Host key verification failed.",
    };
    const resolved = resolveAttachDiagnostic(
      { lastAttachError: freshDiag.summary, lastAttachDiagnostic: freshDiag },
      "remote hub unavailable: attic",
      oldDiag,
    );
    expect(resolved?.summary).toBe(freshDiag.summary);
    expect(resolved?.detail).toBe(freshDiag.detail);
  });
});

describe("hostDiagnostic heal and hostEntryWithEvenerPath", () => {
  test("preserves heal metadata on normalized diagnostics", () => {
    const normalized = normalizeHostDiagnostic("fallback", {
      code: "evener-path-mismatch",
      summary: "path mismatch",
      detail: "raw detail",
      heal: { kind: "adopt-running-path", targetPath: "/Users/jesse/.local/bin/evener" },
    });
    expect(normalized).toEqual({
      code: "evener-path-mismatch",
      summary: "path mismatch",
      detail: "raw detail",
      heal: { kind: "adopt-running-path", targetPath: "/Users/jesse/.local/bin/evener" },
    });
  });

  test("hostEntryWithEvenerPath replaces only evenerPath and preserves every other field", () => {
    const row: HostRow = {
      name: "m5max",
      address: "m5max.ts.net",
      user: "jesse",
      keyPath: "/home/jesse/.ssh/id_ed25519",
      evenerPath: "/old/path/evener",
      configPath: "/Users/jesse/.config/evener/hub.toml",
      addr: "127.0.0.1:9180",
      roots: ["/Users/jesse/git", "/srv/work"],
      origin: "hub.toml",
      generation: 3,
      incarnationId: "inc-3",
      attached: true,
      midAttach: false,
      removed: false,
    };
    expect(hostEntryWithEvenerPath(row, "/Users/jesse/.local/bin/evener")).toEqual({
      address: "m5max.ts.net",
      user: "jesse",
      keyPath: "/home/jesse/.ssh/id_ed25519",
      evenerPath: "/Users/jesse/.local/bin/evener",
      configPath: "/Users/jesse/.config/evener/hub.toml",
      addr: "127.0.0.1:9180",
      roots: ["/Users/jesse/git", "/srv/work"],
    });
  });
});
