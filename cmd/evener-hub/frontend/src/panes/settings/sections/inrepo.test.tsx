import type { LaunchConfigResolved } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, test } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { RepositoryConfigSection } from "./inrepo";
import { shownReasons } from "./reasonTestUtils";

function connectFakeClient(): FakeClient {
  return connectReadyFakeClient((fake) => {
    fake.on("evener/path/validate", ({ path }) => ({ valid: true, path: path === "~" ? "/home" : path }));
    fake.on("evener/paths/complete", () => ({ data: [] }));
  });
}

function resolvedWithRepo(repo: LaunchConfigResolved["repo"]): LaunchConfigResolved {
  return { effective: {}, layers: {}, provenance: {}, repo };
}

/** What the status area shows: empty, loading, error, or the resolved
 * file's trust state (absent when there is no in-repo file). */
function inRepoState(): string | null {
  return screen.getByTestId("inrepo-status").getAttribute("data-state");
}

/** Waits for the absent repository-file state. */
async function noFileFound(): Promise<void> {
  await waitFor(() => expect(inRepoState()).toBe("absent"));
}

beforeEach(() => {
  resetConnectionStoreForTests();
  localStorage.clear();
});

afterEach(() => {
  resetConnectionStoreForTests();
  cleanup();
});

describe("initial load", () => {
  test("resolves the contextual directory rather than lastCwd", async () => {
    localStorage.setItem("lastCwd", "/unrelated");
    const fake = connectFakeClient();
    fake.on("evener/launch/resolve", () => resolvedWithRepo({ path: ".evener/launch.toml", trust: "absent" }));
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    expect(screen.queryByRole("button", { name: /working dir/i })).toBeNull();
    await noFileFound();
    expect(fake.calls.filter((call) => call.method === "evener/launch/resolve").map((call) => call.params)).toEqual([
      { cwd: "/repo", launchOverrides: undefined },
    ]);
  });

  // FIX 2b: the loading phase gets the Loader widget instead of a static
  // "Loading…" string.
  test("shows a Loader while the resolve is in flight", async () => {
    localStorage.setItem("lastCwd", "/unrelated");
    const fake = connectFakeClient();
    let release!: () => void;
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    fake.on("evener/launch/resolve", async () => {
      await gate;
      return resolvedWithRepo({ path: ".evener/launch.toml", trust: "absent" });
    });
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
    expect(inRepoState()).toBe("loading");

    release();
    await noFileFound();
  });

  test("an empty contextual directory issues no RPC", () => {
    const fake = connectFakeClient();
    let called = false;
    fake.on("evener/launch/resolve", () => {
      called = true;
      return resolvedWithRepo(undefined);
    });
    render(<RepositoryConfigSection host="local" cwd="" />);
    expect(inRepoState()).toBe("empty");
    expect(called).toBe(false);
  });

  test("a directory change before connection readiness resolves only the current context", async () => {
    const fake = new FakeClient("idle");
    connectionStore.getState().connect(fake);
    const calls: string[] = [];
    fake.on("evener/launch/resolve", ({ cwd }) => {
      calls.push(cwd);
      return resolvedWithRepo(undefined);
    });
    const view = render(<RepositoryConfigSection host="local" cwd="/initial" />);
    view.rerender(<RepositoryConfigSection host="local" cwd="/current" />);
    expect(calls).toEqual([]);
    act(() => fake.emitReady());
    await waitFor(() => expect(calls).toEqual(["/current"]));
  });
});

describe("trust states", () => {
  test("absent: shows the no-file message and nothing else (no preview, no trust button)", async () => {
    localStorage.setItem("lastCwd", "/unrelated");
    const fake = connectFakeClient();
    fake.on("evener/launch/resolve", () => resolvedWithRepo({ path: ".evener/launch.toml", trust: "absent" }));
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    await noFileFound();
    expect(screen.queryByRole("button", { name: /trust this file/i })).toBeNull();
  });

  test("trusted: shows the content hash, the preview, and no trust button", async () => {
    localStorage.setItem("lastCwd", "/unrelated");
    const fake = connectFakeClient();
    fake.on("evener/launch/resolve", () =>
      resolvedWithRepo({ path: ".evener/launch.toml", trust: "trusted", hash: "abc123", preview: "model = 'x'" }),
    );
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    await waitFor(() => expect(inRepoState()).toBe("trusted"));
    expect(screen.getByText("abc123")).toBeTruthy();
    expect(screen.getByText("model = 'x'")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Copy" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /trust this file/i })).toBeNull();
  });

  test.each(["untrusted", "changed", "rejected"])("%s: shows the trust button", async (trust) => {
    localStorage.setItem("lastCwd", "/unrelated");
    const fake = connectFakeClient();
    fake.on("evener/launch/resolve", () => resolvedWithRepo({ path: ".evener/launch.toml", trust, hash: "abc123" }));
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    await waitFor(() => expect(inRepoState()).toBe(trust));
    expect(screen.getByRole("button", { name: /trust this file/i })).toBeTruthy();
  });
});

describe("trust action", () => {
  test("a pending trust failure belongs only to the directory that submitted it", async () => {
    const fake = connectFakeClient();
    let rejectTrust: (reason: Error) => void = () => {
      throw new Error("trust not started");
    };
    fake.on("evener/launch/resolve", ({ cwd }) =>
      resolvedWithRepo({
        path: `${cwd}/.evener/launch.toml`,
        trust: "untrusted",
        hash: cwd,
        preview: cwd,
      }),
    );
    fake.on(
      "evener/launch/trustRepo",
      () =>
        new Promise((_resolve, reject) => {
          rejectTrust = reject;
        }),
    );
    const view = render(<RepositoryConfigSection host="local" cwd="/old" />);
    await userEvent.setup().click(await screen.findByRole("button", { name: /trust this file/i }));
    view.rerender(<RepositoryConfigSection host="local" cwd="/new" />);
    await screen.findByText("/new");
    await act(async () => rejectTrust(new Error("old approval failed")));
    expect(shownReasons()).not.toContain("trust-failed");
    expect((screen.getByRole("button", { name: /trust this file/i }) as HTMLButtonElement).disabled).toBe(false);
    expect(screen.queryByText("/old")).toBeNull();
  });

  test("a late resolve cannot replace the current directory preview", async () => {
    const fake = connectFakeClient();
    let release: (value: LaunchConfigResolved) => void = () => {
      throw new Error("resolve not started");
    };
    fake.on("evener/launch/resolve", ({ cwd }) =>
      cwd === "/old"
        ? new Promise((resolve) => {
            release = resolve;
          })
        : resolvedWithRepo({ path: `${cwd}/.evener/launch.toml`, trust: "untrusted", hash: cwd, preview: cwd }),
    );
    const view = render(<RepositoryConfigSection host="local" cwd="/old" />);
    view.rerender(<RepositoryConfigSection host="local" cwd="/new" />);
    await screen.findByText("/new");
    await act(async () =>
      release(
        resolvedWithRepo({ path: "/old/.evener/launch.toml", trust: "trusted", hash: "old-hash", preview: "/old" }),
      ),
    );
    expect(inRepoState()).toBe("untrusted");
    expect(screen.queryByText("/old")).toBeNull();
    expect(screen.getByText("/new")).toBeTruthy();
  });

  test("clicking Trust calls trustRepo(cwd, hash) then re-resolves", async () => {
    localStorage.setItem("lastCwd", "/unrelated");
    const fake = connectFakeClient();
    let resolveCalls = 0;
    fake.on("evener/launch/resolve", () => {
      resolveCalls += 1;
      return resolveCalls === 1
        ? resolvedWithRepo({ path: ".evener/launch.toml", trust: "untrusted", hash: "abc123" })
        : resolvedWithRepo({ path: ".evener/launch.toml", trust: "trusted", hash: "abc123" });
    });
    fake.on("evener/launch/trustRepo", () =>
      resolvedWithRepo({ path: ".evener/launch.toml", trust: "trusted", hash: "abc123" }),
    );
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: /trust this file/i }));
    await waitFor(() => expect(inRepoState()).toBe("trusted"));
    expect(fake.calls.filter((call) => call.method === "evener/launch/trustRepo").map((call) => call.params)).toEqual([
      { cwd: "/repo", hash: "abc123" },
    ]);
    expect(resolveCalls).toBe(2);
  });

  test("a trust failure appends an inline error while keeping the preview/note visible", async () => {
    localStorage.setItem("lastCwd", "/unrelated");
    const fake = connectFakeClient();
    fake.on("evener/launch/resolve", () =>
      resolvedWithRepo({ path: ".evener/launch.toml", trust: "untrusted", hash: "abc123", preview: "model = 'x'" }),
    );
    fake.on("evener/launch/trustRepo", () => {
      throw new Error("file changed since review");
    });
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: /trust this file/i }));
    // error is converted via friendlyErrorMessage: raw JS errors become the generic message
    await waitFor(() => expect(shownReasons()).toContain("trust-failed"));
    // Assert the raw string no longer appears
    expect(screen.queryByText(/file changed since review/)).toBeNull();
    expect(screen.getByText("model = 'x'")).toBeTruthy();
    expect(inRepoState()).toBe("untrusted");
  });
});

describe("resolve failure", () => {
  test("shows the load-failed state without the raw error", async () => {
    localStorage.setItem("lastCwd", "/unrelated");
    const fake = connectFakeClient();
    fake.on("evener/launch/resolve", () => {
      throw new Error("boom");
    });
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    // error is converted via friendlyErrorMessage: raw JS errors become the generic message
    await waitFor(() => expect(inRepoState()).toBe("error"));
    // Assert the raw string no longer appears
    expect(screen.queryByText(/boom/)).toBeNull();
  });
});

describe("the project's other files", () => {
  const file = (name: string, trust: string) => ({
    path: `/repo/.evener/${name}`,
    trust,
    hash: `hash of ${name}`,
    preview: `text of ${name}`,
  });

  test("shows only the files the project has", async () => {
    const fake = connectFakeClient();
    fake.on("evener/launch/resolve", () => ({
      ...resolvedWithRepo({ path: ".evener/launch.toml", trust: "absent" }),
      local: { path: "/repo/.evener/launch.local.toml", trust: "absent" },
      mcp: file("mcp.json", "untrusted"),
    }));
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    const mcpRegion = await screen.findByRole("region", { name: ".evener/mcp.json" });
    expect(within(mcpRegion).getByRole("button", { name: /trust this file/i })).toBeTruthy();
    expect(screen.queryByRole("region", { name: ".evener/launch.local.toml" })).toBeNull();
  });

  test("reviews each named MCP file by its own path, without approving mcp.json", async () => {
    const fake = connectFakeClient();
    const named = ["/repo/tools/first.json", "/elsewhere/second.json"].map((path) => ({
      ...file("mcp.json", "untrusted"),
      path,
      hash: `hash of ${path}`,
    }));
    fake.on("evener/launch/resolve", () => ({
      ...resolvedWithRepo(undefined),
      mcp: file("mcp.json", "untrusted"),
      namedMcp: named,
    }));
    const approved: unknown[] = [];
    fake.on("evener/launch/trustRepo", (params) => {
      approved.push(params);
      return resolvedWithRepo(undefined);
    });
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    expect(await screen.findByRole("region", { name: ".evener/mcp.json" })).toBeTruthy();
    expect(screen.getByRole("region", { name: "tools/first.json" })).toBeTruthy();
    const second = screen.getByRole("region", { name: "/elsewhere/second.json" });
    await userEvent.setup().click(within(second).getByRole("button", { name: /trust this file/i }));
    expect(approved).toEqual([{ cwd: "/repo", hash: "hash of /elsewhere/second.json", file: "mcp.json" }]);
  });

  test("shows every line of a long file, so nothing is approved unseen", async () => {
    const fake = connectFakeClient();
    const preview = ["first line", ...Array.from({ length: 300 }, (_, i) => `# filler ${i}`)].join("\n");
    fake.on("evener/launch/resolve", () => ({
      ...resolvedWithRepo({ path: ".evener/launch.toml", trust: "untrusted", hash: "abc123", preview }),
      mcp: { ...file("mcp.json", "untrusted"), preview: preview.replace("first line", "first server") },
    }));
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    expect(await screen.findByText(/first line/)).toBeTruthy();
    expect(screen.getByText(/first server/)).toBeTruthy();
  });

  test("offers no approval for a file that can't be read as settings", async () => {
    const fake = connectFakeClient();
    fake.on("evener/launch/resolve", () => ({
      ...resolvedWithRepo({ path: ".evener/launch.toml", trust: "absent" }),
      local: { path: "/repo/.evener/launch.local.toml", trust: "untrusted", preview: "sandbox = [" },
    }));
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    await screen.findByRole("region", { name: ".evener/launch.local.toml" });
    expect(screen.queryByRole("button", { name: /trust this file/i })).toBeNull();
  });

  test.each(["launch.local.toml", "mcp.json"])("approving %s names that file and its hash", async (name) => {
    const fake = connectFakeClient();
    const other = name === "mcp.json" ? "launch.local.toml" : "mcp.json";
    const trusted = new Set<string>();
    const answer = () => ({
      ...resolvedWithRepo({ path: ".evener/launch.toml", trust: "absent" }),
      local: file("launch.local.toml", trusted.has("launch.local.toml") ? "trusted" : "untrusted"),
      mcp: file("mcp.json", trusted.has("mcp.json") ? "trusted" : "untrusted"),
    });
    fake.on("evener/launch/resolve", answer);
    fake.on("evener/launch/trustRepo", () => {
      trusted.add(name);
      return answer();
    });
    render(<RepositoryConfigSection host="local" cwd="/repo" />);
    const target = await screen.findByRole("region", { name: `.evener/${name}` });
    await userEvent.setup().click(within(target).getByRole("button", { name: /trust this file/i }));
    await waitFor(() =>
      expect(
        within(screen.getByRole("region", { name: `.evener/${name}` })).queryByRole("button", {
          name: /trust this file/i,
        }),
      ).toBeNull(),
    );
    expect(fake.calls.filter((call) => call.method === "evener/launch/trustRepo").map((call) => call.params)).toEqual([
      { cwd: "/repo", hash: `hash of ${name}`, file: name },
    ]);
    expect(
      within(screen.getByRole("region", { name: `.evener/${other}` })).getByRole("button", {
        name: /trust this file/i,
      }),
    ).toBeTruthy();
    expect(screen.getAllByRole("button", { name: /trust this file/i })).toHaveLength(1);
  });
});
