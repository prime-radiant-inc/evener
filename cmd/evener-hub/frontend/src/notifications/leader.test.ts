import { afterEach, beforeEach, describe, expect, test } from "vitest";
import { electLeader, isLeader, resetLeaderForTests } from "./leader";

function setLocks(value: unknown): void {
  Object.defineProperty(navigator, "locks", { value, configurable: true });
}

beforeEach(() => {
  resetLeaderForTests();
});
afterEach(() => {
  setLocks(undefined);
  resetLeaderForTests();
});

describe("electLeader (Web Locks only)", () => {
  test("acquiring the lock makes this tab the leader", async () => {
    setLocks({
      request(name: string, _options: LockOptions, acquire: LockGrantedCallback<unknown>) {
        return Promise.resolve(acquire({ name, mode: "exclusive" }));
      },
    });
    electLeader();
    await Promise.resolve();
    expect(isLeader()).toBe(true);
  });

  test("a follower waits for the exclusive lock and takes over when the owner closes", async () => {
    let releaseOwner!: () => void;
    const occupied = new Promise<void>((resolve) => {
      releaseOwner = resolve;
    });
    setLocks({
      request(name: string, options: LockOptions, acquire: LockGrantedCallback<unknown>) {
        if (options.ifAvailable) return Promise.resolve(acquire(null));
        return occupied.then(() => acquire({ name, mode: options.mode ?? "exclusive" }));
      },
    });
    electLeader();
    await Promise.resolve();
    expect(isLeader()).toBe(false);
    releaseOwner();
    await Promise.resolve();
    expect(isLeader()).toBe(true);
  });

  test("no Web Locks API at all ⇒ every tab is leader (duplicate beats silent)", () => {
    setLocks(undefined);
    electLeader();
    expect(isLeader()).toBe(true);
  });

  test("a request that rejects falls back to leader", async () => {
    setLocks({ request: () => Promise.reject(new Error("denied")) });
    electLeader();
    await Promise.resolve();
    await Promise.resolve();
    expect(isLeader()).toBe(true);
  });

  test("a request that throws synchronously falls back to leader", () => {
    setLocks({
      request: () => {
        throw new Error("boom");
      },
    });
    electLeader();
    expect(isLeader()).toBe(true);
  });

  test("starts as a follower before election runs", () => {
    expect(isLeader()).toBe(false);
  });
});
