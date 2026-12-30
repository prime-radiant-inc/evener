// Each tab queues one exclusive Web Lock request. The browser grants the
// next request when the previous owner closes or reloads, so an existing
// follower takes over without polling. Without Web Locks, prefer possible
// duplicate alerts to silence.
const LOCK_NAME = "evener-hub-os-leader";

let leader = false;

// Whether this tab may fire OS/sound alerts. Read at fire time (not election
// time), so the async election settling before the first real transition is
// all the ordering this needs.
export function isLeader(): boolean {
  return leader;
}

export function electLeader(): void {
  const locks = navigator.locks;
  if (!locks?.request) {
    leader = true;
    return;
  }
  try {
    locks
      .request(LOCK_NAME, { mode: "exclusive" }, (lock) => {
        if (lock) {
          leader = true;
          // Hold the lock for this tab's lifetime: never resolves.
          return new Promise<void>(() => undefined);
        }
        leader = false;
        return Promise.resolve();
      })
      .catch(() => {
        leader = true;
      });
  } catch {
    leader = true;
  }
}

// Test-only: force the elected state (mirrors the legacy's setLeaderForTest,
// so an edge-fire test can exercise the leader/follower gate without a real
// Web Locks round trip). No production code should call these.
export function setLeaderForTests(value: boolean): void {
  leader = value;
}

export function resetLeaderForTests(): void {
  leader = false;
}
