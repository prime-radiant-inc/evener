import { expect, test } from "vitest";
import type { ThreadModel } from "./model";
import { applyNotification } from "./reducer";
import { quotaRetry, testHydrate, testThread } from "./testing/reducerTestKit";
import { applyReadModel, applyReadResponse, hydrateThread, pruneBackgroundHistoryBodies } from "./transcriptHistory";
import type { Thread, Turn } from "./types.gen";

// A model call waiting out a usage limit is a WORKING session whose daemon
// samples the wait into the same failure summary a failed turn carries, with
// the instant it resumes by itself. A reload has only that read: the modelRetry
// notification that explained the wait live is gone. Carrying the instant on
// the model is what lets the pane still say when the call resumes instead of
// reading the session as silent and possibly stalled.
test("a reload rehydrates the instant a usage-limit wait resumes from the read's failure summary", () => {
  const resumesAt = Date.parse("2026-11-07T14:30:00Z");
  const thread = testThread({
    status: { type: "active" },
    evener: { failure: { title: "Usage limit reached", resumesAt, waitStartedAt: 1 } },
  });

  const reloaded = hydrateThread({ thread }, thread.evener.ref, 1000);

  expect(reloaded.quotaResumesAt).toBe(new Date(resumesAt).toISOString());
  expect(reloaded.quotaWaitStartedAt).toBe(1);
  // The live retry state is ephemeral by design (the read carries none), which
  // is exactly why the instant cannot live on it.
  expect(reloaded.modelRetry).toBeUndefined();
});

// The anti-installation contract's read half: a daemon that predates the
// stamp sends the failure summary with a resume instant and no stamp, and that
// summary installs NOTHING on the pane's model — no deadline at hydrate, so a
// cold reload shows no wait in the pane. The sidebar's row still shows the
// wait from the owning root's roster sample, which is a different producer
// this merge never touches. This is the documented limitation: an older
// daemon shows no wait in the pane, period.
test("an unstamped failure summary installs no deadline on hydrate", () => {
  const resumesAt = Date.parse("2026-11-07T14:30:00Z");
  const thread = testThread({
    status: { type: "active" },
    evener: { failure: { title: "Usage limit reached", resumesAt } },
  });

  const reloaded = hydrateThread({ thread }, thread.evener.ref, 1000);

  expect(reloaded.quotaResumesAt).toBeUndefined();
  expect(reloaded.quotaWaitStartedAt).toBeUndefined();
  expect(reloaded.modelRetry).toBeUndefined();
});

// The same gate on the live merge: an unstamped read's deadline installs
// nothing. A daemon that predates the stamp never stamps its own waits, so a
// model holding a stamped wait cannot meet one of its reads (the wait's
// producer and the read's producer are the same daemon); the shape to pin is
// the install refusal itself — the merge leaves a wait-free model exactly as
// it was, and a hold that predates the cut is unaffected.
test("an unstamped read's deadline installs nothing through the merge", () => {
  const resumesAt = Date.parse("2026-11-07T14:30:00Z");
  const model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const legacyRead = testThread({
    status: { type: "active" },
    evener: { activeTurnId: "turn_1", failure: { title: "Usage limit reached", resumesAt: resumesAt + 3_600_000 } },
  });
  const after = applyReadResponse(model, { thread: legacyRead }, 2000);

  // Nothing installed: no deadline, no stamp, no chip.
  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry).toBeUndefined();
});

// The wait ends at its reset OR early - a steer or a model switch retries at
// once - so a later read whose failure names no resume time must clear the
// instant rather than leave the pane counting down a wait that already ended.
test("a later read whose failure names no resume time clears the held instant", () => {
  const resumesAt = Date.parse("2026-11-07T14:30:00Z");
  const waiting = testThread({
    status: { type: "active" },
    evener: { failure: { title: "Usage limit reached", resumesAt, waitStartedAt: 1 } },
  });
  const held = hydrateThread({ thread: waiting }, waiting.evener.ref, 1000);
  expect(held.quotaResumesAt).toBeDefined();
  expect(held.quotaWaitStartedAt).toBe(1);

  const resumed = testThread({ status: { type: "active" } });
  const after = applyReadResponse(held, { thread: resumed }, 2000);

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
});

// A read is the authority on which wait stands: the server refreshes the
// failure facet before taking the read cut, so a read carrying a NEWER
// stamped wait retires the older wait the model still holds — chip,
// deadline and stamp together — and adopts the newer wait's own facts.
test("a read carrying a newer stamped wait retires the older wait's retry", () => {
  const firstDeadline = Date.parse("2026-11-07T14:30:00Z");
  const secondDeadline = Date.parse("2026-11-07T20:30:00Z");
  // The pane holds the first wait live: chip from its start announcement.
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 1,
      resumesAt: firstDeadline,
      model: "first/model",
    }),
    1500,
  );
  expect(model.quotaWaitStartedAt).toBe(1);
  expect(model.modelRetry?.model).toBe("first/model");

  // The read the daemon answers mid-second-wait: its failure summary carries
  // the second wait's stamp and instant.
  const second = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: secondDeadline, waitStartedAt: 2 },
    },
  });
  const after = applyReadResponse(model, { thread: second }, 2000);

  expect(after.quotaWaitStartedAt).toBe(2);
  expect(after.quotaResumesAt).toBe(new Date(secondDeadline).toISOString());
  // The older wait's chip went with it: the read carries no chip metadata,
  // and the older wait's model tag must not answer for the newer wait.
  expect(after.modelRetry?.model).toBeUndefined();
});

// A read whose failure names no wait clears the held wait's whole record and
// records the ended stamp from the wait it dropped, so a later buffered frame
// or read that still captured the ended wait cannot restamp it. The wait's own
// positive-delay chip retires with it even though the read still names the
// retrying turn running: this read discovered the wait had ended before its
// wake reached this client, so the chip is the ended wait's metadata, not the
// retry's progress.
test("a wait-free read clears the held stamped wait and records its ended stamp", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      resumesAt: deadline,
    }),
    1500,
  );
  expect(model.quotaWaitStartedAt).toBe(4);

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: resumed }, 2000);
  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(4);
  expect(after.modelRetry).toBeUndefined();
});

// A read that captured the wait while it still stood must be refused by the
// retirement marker, not re-admitted: this is the delayed-read race the
// ended stamp exists for (an early wake cleared the pane, the in-flight read
// still shows the wait).
test("a read still naming an ended wait's stamp does not resurrect it", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 5,
      resumesAt: deadline,
    }),
    1500,
  );
  // The wake ends the wait before the read's response arrives.
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 5,
      delayMs: 0,
    }),
    1600,
  );
  expect(model.quotaWaitEndedStamp).toBe(5);

  // The read's cut was taken while the wait stood: its failure summary still
  // names the ended wait's stamp and instant.
  const staleRead = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 5 },
    },
  });
  const after = applyReadResponse(model, { thread: staleRead }, 2000);
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(5);
});

// The held state: boot generation "1" has a stamped quota
// wait (stamp 5) that its zero-delay wake already ended, so the model carries
// the retirement marker into whatever read applies next.
function endedQuotaWaitOnBootOne(): ThreadModel {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = hydrateThread(
    {
      thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
    },
    "ref_t",
    1000,
  );
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 5,
      resumesAt: deadline,
    }),
    1500,
  );
  return applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 5,
      delayMs: 0,
    }),
    1600,
  );
}

// The first accepted read after a daemon restart can already
// show the new boot's wait. The merge spreads the reconciliation's fields
// over the held model, and nothing in the read names the previous boot's
// retirement marker, so the marker must be cleared explicitly or it outlives
// the runtime that minted it and hides the new boot's later waits.
test("a boot-restart read that installs the new boot's first wait clears the previous boot's retirement marker", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const model = endedQuotaWaitOnBootOne();
  expect(model.history?.bootGeneration).toBe("1");
  expect(model.quotaWaitEndedStamp).toBe(5);

  const restarted = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 1 },
    },
  });
  const after = applyReadResponse(model, { thread: restarted, bootGeneration: "2" }, 2000);

  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.quotaWaitEndedStamp).toBeUndefined();
});

// The same hazard through applyReadModel, where the runtime change is the
// instance id (a restored delegate behind a new daemon) rather than the boot
// generation. The fresh hydrated read names boot generation "1" too, so only
// the instance comparison can void the previous runtime's marker.
test("a read that installs a new instance's first wait clears the previous instance's retirement marker", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const held: ThreadModel = { ...endedQuotaWaitOnBootOne(), instanceId: "a" };
  expect(held.quotaWaitEndedStamp).toBe(5);

  const restarted = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 1 },
    },
  });
  const fresh: ThreadModel = {
    ...hydrateThread(
      { thread: restarted, bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length: 1 } },
      "ref_t",
      2000,
    ),
    instanceId: "b",
  };
  const after = applyReadModel(held, fresh);

  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.quotaWaitEndedStamp).toBeUndefined();
});

// The other side: a same-runtime read that installs a newer wait
// must keep the retirement marker. The marker refuses a later delayed read
// that still names an ended wait, and it orders only the stamps of the
// runtime that minted it.
test("a same-runtime read that installs a newer wait keeps the retirement marker", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const model = endedQuotaWaitOnBootOne();
  expect(model.quotaWaitEndedStamp).toBe(5);

  const sameRuntime = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 7 },
    },
  });
  const after = applyReadResponse(
    model,
    { thread: sameRuntime, bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length: 1 } },
    2000,
  );

  expect(after.quotaWaitStartedAt).toBe(7);
  expect(after.quotaWaitEndedStamp).toBe(5);
});

// The held state for the restart tests below: boot generation "1" still
// holds a stamped quota wait (stamp 1) with the live chip its start
// announcement installed. The wait has NOT ended, so the model carries no
// retirement marker yet.
function liveQuotaWaitOnBootOne(): ThreadModel {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const model = hydrateThread(
    {
      thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
    },
    "ref_t",
    1000,
  );
  return applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 1,
      resumesAt: deadline,
      model: "wait/model",
    }),
    1500,
  );
}

// A runtime change voids every stamp the previous runtime left, so a
// wait-free first read after a restart must retire the previous runtime's
// whole wait — deadline, stamp and chip. The runtime-change guard therefore
// reads the held wait's own stamp BEFORE the stamp comparisons zero it:
// against the zeroed value the guard sees no held wait and carries the old
// deadline and chip into the new turn.
test("a wait-free read after a daemon restart retires the previous runtime's held wait", () => {
  const model = liveQuotaWaitOnBootOne();
  expect(model.history?.bootGeneration).toBe("1");
  expect(model.quotaWaitStartedAt).toBe(1);
  expect(model.quotaResumesAt).toBeDefined();
  expect(model.modelRetry).toBeDefined();

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: resumed, bootGeneration: "2" }, 2000);
  // The read applied as a replacement; the assertions below are about the
  // reconciliation that ran with it, not about a discarded read.
  expect(after.history?.bootGeneration).toBe("2");

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry).toBeUndefined();
});

// The same rule on a SECOND restart. The read that installed boot 2's first
// wait cleared boot 1's retirement marker, so a guard that checked only the
// marker would miss the wait boot 2 still holds: the original held stamp is
// what the guard must read.
test("a wait-free read after a second restart retires the new runtime's held wait", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const restarted = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 1 },
    },
  });
  const afterRestart = applyReadResponse(endedQuotaWaitOnBootOne(), { thread: restarted, bootGeneration: "2" }, 2000);
  expect(afterRestart.quotaResumesAt).toBeDefined();
  expect(afterRestart.quotaWaitStartedAt).toBe(1);
  expect(afterRestart.quotaWaitEndedStamp).toBeUndefined();

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(afterRestart, { thread: resumed, bootGeneration: "3" }, 2500);
  expect(after.history?.bootGeneration).toBe("3");

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry).toBeUndefined();
});

// A saved-history fallback is not a runtime change: the fallback was served
// without the daemon, so its daemonless token says nothing about whether the
// live daemon still serves the held wait. The read leaves the pane's quota
// state exactly as it stands — deadline, stamp and chip alike.
test("a saved-history fallback read keeps the held quota wait and chip", () => {
  const model = liveQuotaWaitOnBootOne();
  const deadline = model.quotaResumesAt;
  expect(model.quotaWaitStartedAt).toBe(1);
  expect(model.modelRetry).toBeDefined();

  const fallbackRead = {
    thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
    bootGeneration: "",
    epoch: 0,
    snapshot: { incarnation: "saved-inc", length: 1 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-failed",
    asOf: "2026-11-08T00:00:01Z",
  };
  const after = applyReadResponse(model, fallbackRead, 2000);
  expect(after.lastFrameAt).toBe(2000);

  expect(after.quotaResumesAt).toBe(deadline);
  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.modelRetry).toBe(model.modelRetry);
});

// The same fallback through the hydrated-model entry point: the fresh read
// names the saved index and its daemonless (empty) boot token differs from
// the held live token, which must not read as a runtime change.
test("a saved-history fallback merged through applyReadModel keeps the held quota wait and chip", () => {
  const model = liveQuotaWaitOnBootOne();
  const deadline = model.quotaResumesAt;
  const fallbackRead = {
    thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
    bootGeneration: "",
    epoch: 0,
    snapshot: { incarnation: "saved-inc", length: 1 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-failed",
    asOf: "2026-11-08T00:00:01Z",
  };
  const fresh = hydrateThread(fallbackRead, "ref_t", 2000);
  expect(fresh.servingFacts?.servedFrom).toBe("saved-index");

  const after = applyReadModel(model, fresh);
  expect(after.lastFrameAt).toBe(2000);

  expect(after.quotaResumesAt).toBe(deadline);
  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.modelRetry).toBe(model.modelRetry);
});

// A SUCCESS the hub serves from the saved index without a fallback reason
// carries the daemonless token too: it names recorded history, not the live
// daemon. Against the held live token it looks like a runtime change, but it
// may neither displace the live source nor retire what that source published
// (bootGeneration.ts: a success carrying `daemonless` is saved-history
// provenance).
test("a daemonless saved-index read keeps the held quota wait and chip", () => {
  const model = liveQuotaWaitOnBootOne();
  const deadline = model.quotaResumesAt;
  const savedRead = {
    thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
    bootGeneration: "daemonless",
    epoch: 9,
    snapshot: { incarnation: "saved-inc", length: 1 },
    servedFrom: "saved-index",
    asOf: "2026-11-08T00:00:01Z",
  };
  const after = applyReadResponse(model, savedRead, 2000);
  // The read applied as a replacement; the assertions below are about the
  // reconciliation that ran with it, not about a discarded read.
  expect(after.lastFrameAt).toBe(2000);
  expect(after.history?.bootGeneration).toBe("daemonless");

  expect(after.quotaResumesAt).toBe(deadline);
  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.modelRetry).toBe(model.modelRetry);
});

// A live read whose window came back empty still names the live daemon: the
// hub fills the window from saved history but keeps the live boot token
// (fallbackHistoryIdentity). That is a confirmed runtime change, so the
// previous runtime's wait must not survive it — the saved window is no
// reason to keep a deadline the new daemon does not have.
test("a live-read-empty read from a restarted daemon retires the previous runtime's held wait", () => {
  const model = liveQuotaWaitOnBootOne();
  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const liveRead = {
    thread: resumed,
    bootGeneration: "2",
    epoch: 2,
    snapshot: { incarnation: "inc-2", length: 1 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-empty",
    asOf: "2026-11-08T00:00:01Z",
  };
  const after = applyReadResponse(model, liveRead, 2000);
  expect(after.lastFrameAt).toBe(2000);

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry).toBeUndefined();
});

// The same-runtime control: a wait-free read on the runtime that minted the
// held wait still retires it and records its stamp as the retirement marker,
// so the runtime-change rule above does not swallow the ordinary retirement.
test("a wait-free same-runtime read still records the held wait's retirement marker", () => {
  const model = liveQuotaWaitOnBootOne();
  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(
    model,
    { thread: resumed, bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length: 1 } },
    2000,
  );
  expect(after.lastFrameAt).toBe(2000);

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(1);
  expect(after.modelRetry).toBeUndefined();
});

// A restart retires the previous runtime's QUOTA wait, never an ordinary
// provider retry: a non-quota chip says nothing about the quota wait, and the
// reconciliation is not its authority. The reducer installs such a chip
// without clearing a held quota wait, so both can stand together.
test("a wait-free restart read keeps an ordinary provider retry chip", () => {
  let model = liveQuotaWaitOnBootOne();
  model = applyNotification(
    model,
    quotaRetry({
      threadId: "thr_t",
      ref: "ref_t",
      turnId: "turn_1",
      attempt: 2,
      maxAttempts: 3,
      delayMs: 1_000,
      errorClass: "rate_limit",
      statusCode: 429,
      groupElapsedMs: 10_000,
      attemptCap: 3,
    }),
    1600,
  );
  expect(model.modelRetry?.errorClass).toBe("rate_limit");
  expect(model.quotaWaitStartedAt).toBe(1);

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: resumed, bootGeneration: "2" }, 2000);
  expect(after.history?.bootGeneration).toBe("2");

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry?.errorClass).toBe("rate_limit");
});

// A mid-wait read refreshes the instant and keeps everything the live
// announcement gave the chip — the read carries no chip metadata of its own,
// so the model tag, elapsed sample, and receipt instant survive the refresh.
test("an equal-stamp read refreshes the deadline and keeps the live chip", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 21,
      resumesAt: deadline,
      model: "wait/model",
      groupElapsedMs: 42_000,
    }),
    1500,
  );
  expect(model.modelRetry?.model).toBe("wait/model");
  expect(model.modelRetry?.groupElapsedMs).toBe(42_000);

  const sameWait = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline + 1_000, waitStartedAt: 21 },
    },
  });
  const after = applyReadResponse(model, { thread: sameWait }, 2000);

  expect(after.quotaResumesAt).toBe(new Date(deadline + 1_000).toISOString());
  expect(after.quotaWaitStartedAt).toBe(21);
  // The chip and every field the live announcement set survive the refresh.
  expect(after.modelRetry?.model).toBe("wait/model");
  expect(after.modelRetry?.groupElapsedMs).toBe(42_000);
  expect(after.modelRetry?.receivedAt).toBe(1500);
});

// An ordinary provider retry is not a quota wait: a read that carries no wait
// facts must not retire it, whatever its error class. The wait reconciliation
// decides only quota-wait state.
test("a wait-free read keeps an ordinary provider retry", () => {
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    quotaRetry({
      threadId: "thr_t",
      ref: "ref_t",
      turnId: "turn_1",
      attempt: 2,
      maxAttempts: 3,
      delayMs: 1_000,
      errorClass: "rate_limit",
      statusCode: 429,
      groupElapsedMs: 10_000,
      attemptCap: 3,
    }),
    1500,
  );
  expect(model.modelRetry?.errorClass).toBe("rate_limit");

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: resumed }, 2000);
  expect(after.modelRetry?.errorClass).toBe("rate_limit");
  expect(after.modelRetry?.attempt).toBe(2);
});

// The wake's zero-delay chip is the retry's progress state, and a read that
// still names that retrying turn running is not news about the call: the chip
// stands (the test below). A read that names NO active turn — or another
// turn, or one whose runtime changed — no longer names the retrying call
// running, so the leftover chip is the ended wait's last artifact and the read
// retires it: the read is the authority on presence, and a chip left over
// from an ended wait would show stale retry progress with nothing behind it.
// An ordinary provider retry's chip is not this reconciliation's to retire
// (the test above).
test("a wait-free read that no longer names the retrying turn retires the leftover zero-delay chip", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  // The wait starts...
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      resumesAt: deadline,
    }),
    1500,
  );
  expect(model.quotaWaitStartedAt).toBe(4);
  // ...and its wake clears the hold, leaving the progress chip and the ended
  // stamp.
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      delayMs: 0,
    }),
    1600,
  );
  expect(model.quotaResumesAt).toBeUndefined();
  expect(model.modelRetry?.delayMs).toBe(0);
  expect(model.quotaWaitEndedStamp).toBe(4);

  // The wait-free read names no active turn, so it does not name the
  // retrying call running: the leftover chip retires.
  const resumed = testThread({ status: { type: "active" } });
  const after = applyReadResponse(model, { thread: resumed }, 2000);
  expect(after.modelRetry).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(4);
});

// The wake's zero-delay chip is the retry's PROGRESS state, not the wait's own
// metadata, so a read that lands while the resumed call is still in flight
// (it still names the same turn running on the same runtime) is not news
// about the call: the chip and its receipt instant survive. The status fold
// draws the same line — reducer.ts's endedWaitChip retires only the chip's
// positive delay.
test("a wait-free read of the same running turn keeps the wake's zero-delay chip", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  // The wait starts...
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      resumesAt: deadline,
    }),
    1500,
  );
  // ...and its wake clears the hold, leaving the progress chip and the ended
  // stamp.
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      delayMs: 0,
    }),
    1600,
  );
  expect(model.quotaResumesAt).toBeUndefined();
  expect(model.modelRetry?.delayMs).toBe(0);
  expect(model.quotaWaitEndedStamp).toBe(4);

  // The read lands mid-retry: the retrying call's turn is still the running
  // one, so the read says nothing about the call.
  const read = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: read }, 2000);

  expect(after.modelRetry).toBeDefined();
  expect(after.modelRetry?.delayMs).toBe(0);
  expect(after.modelRetry?.attempt).toBe(1);
  expect(after.modelRetry?.receivedAt).toBe(1600);
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(4);
  expect(after.quotaResumesAt).toBeUndefined();
});

// The retrying turn as a read reports it: the pre-wake steer the client
// already holds, plus whatever the read carries now.
type RetryReadItem = {
  id: string;
  type: "userMessage" | "agentMessage" | "reasoning" | "commandExecution" | "steering";
  version?: number;
};

function retryReadTurn(items: RetryReadItem[]): Turn {
  return {
    id: "turn_1",
    status: "active",
    itemsView: "fragment",
    items: items.map((item) => ({
      id: item.id,
      turnId: "turn_1",
      type: item.type,
      text: item.id,
      status: "completed",
      version: item.version,
    })),
  } as Turn;
}

// The held state the post-wake table shares: turn_1 running, holding the
// pre-wake steer; the wait starts (stamp 4) and its wake leaves the zero-delay
// chip and the ended stamp 4.
function modelAwaitingRetriedOutput(start?: ThreadModel): ThreadModel {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model =
    start ??
    testHydrate({
      status: { type: "active" },
      evener: { activeTurnId: "turn_1" },
      turns: [retryReadTurn([{ id: "item_user", type: "userMessage" }])],
    });
  // The wait starts...
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      resumesAt: deadline,
    }),
    1500,
  );
  // ...and its wake clears the hold, leaving the progress chip and the ended
  // stamp.
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      delayMs: 0,
    }),
    1600,
  );
  return model;
}

// The retried call as a recovering read reports it: the pre-wake steer the
// client already holds, plus the post-wake output it does not.
function retriedOutputTurn(): Turn {
  return retryReadTurn([
    { id: "item_user", type: "userMessage" },
    { id: "item_out", type: "agentMessage", version: 6 },
  ]);
}

function liveReadOfRetriedOutput(): Thread {
  return testThread({
    status: { type: "active" },
    evener: { activeTurnId: "turn_1" },
    turns: [retriedOutputTurn()],
  });
}

// A read the hub serves from the saved index because the live read failed. It
// names no live daemon and may not retire the held wait (#7338), but it carries
// the retried call's post-wake output all the same.
function savedFallbackRead(turns: Turn[]) {
  return {
    thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" }, turns }),
    bootGeneration: "",
    epoch: 0,
    snapshot: { incarnation: "saved-inc", length: 1 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-failed",
    asOf: "2026-11-08T00:00:01Z",
  };
}

type PostWakeReadRow = {
  name: string;
  entryPoint: "applyReadResponse" | "applyReadModel";
  heldItems: RetryReadItem[];
  hydrateWithSnapshot?: boolean;
  pruneHeld?: boolean;
  fallback?: "applyReadResponse" | "applyReadModel";
  fallbackAdoptsOutput?: boolean;
  readItems: RetryReadItem[];
  outcome: "retired" | "kept";
  checkResumesAt?: boolean;
  checkReceipt?: boolean;
};

const postWakeReadRows: PostWakeReadRow[] = [
  {
    // The wake's zero-delay chip reports the retry's progress, so a read that
    // shows model output the client does not hold is the call producing
    // something after the wake and leaves the chip nothing to describe.
    name: "a wait-free read that shows post-wake model output in the retrying turn retires the zero-delay chip",
    entryPoint: "applyReadResponse",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
    checkResumesAt: true,
  },
  {
    // A re-issued model-output item is output even when its identity is old:
    // the daemon raises the version when the entry that produced it grew.
    name: "a wait-free read that re-issues a model-output item at a higher version retires the zero-delay chip",
    entryPoint: "applyReadResponse",
    heldItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 3 },
    ],
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
  },
  {
    // A pruned background model keeps identities and versions in recorded
    // history but drops the rows from display turns. Restoring the same
    // recorded row is not output, so the comparison uses the recorded side.
    name: "a pruned background model keeps the zero-delay chip when the read restores an already-recorded row",
    entryPoint: "applyReadResponse",
    heldItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 3 },
    ],
    hydrateWithSnapshot: true,
    pruneHeld: true,
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 3 },
    ],
    outcome: "kept",
  },
  {
    // The mobile shape (applyReadModel on a caller-hydrated model) gets the
    // same verdict from the same guard: the read's recorded turns carry the
    // output.
    name: "applyReadModel retires the zero-delay chip when the hydrated read shows new model output",
    entryPoint: "applyReadModel",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
  },
  {
    // A saved-index fallback carrying the retried call's post-wake output is
    // not authority on the wait, so its own arrival leaves the wake's
    // zero-delay chip standing while its merge adopts that output into held
    // history. Comparing the next live read against that enriched cache would
    // call the same version old and leave the chip saying a finished call is
    // retrying: the fallback merge must not consume the evidence the live read
    // retires the chip with.
    name: "a saved-index fallback read cannot consume the post-wake output a later live read retires the chip with",
    entryPoint: "applyReadResponse",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    fallback: "applyReadResponse",
    fallbackAdoptsOutput: true,
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
  },
  {
    // The mobile shape gets the same protection: the fallback merge through
    // applyReadModel must not hide the output its own hydration adopted.
    name: "applyReadModel keeps the post-wake output evidence across a saved-index fallback merge",
    entryPoint: "applyReadModel",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    hydrateWithSnapshot: true,
    fallback: "applyReadModel",
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
  },
  {
    // The same running turn with nothing the client does not already hold is
    // not news about the call: the chip and its receipt instant stand.
    name: "a wait-free read that shows only already-held items in the retrying turn keeps the zero-delay chip",
    entryPoint: "applyReadResponse",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    readItems: [{ id: "item_user", type: "userMessage" }],
    outcome: "kept",
    checkReceipt: true,
  },
  {
    // A steer arriving mid-grind is not model output: it does not retire the
    // chip the way an assistant message, reasoning row, or generated command
    // does.
    name: "a wait-free read that adds only a user steer to the retrying turn keeps the zero-delay chip",
    entryPoint: "applyReadResponse",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_steer", type: "steering" },
    ],
    outcome: "kept",
    checkReceipt: true,
  },
];

test.each(postWakeReadRows)("$name", (row) => {
  const held = row.hydrateWithSnapshot
    ? hydrateThread(
        {
          thread: testThread({
            status: { type: "active" },
            evener: { activeTurnId: "turn_1" },
            turns: [retryReadTurn(row.heldItems)],
          }),
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: "inc-1", length: 1 },
        },
        "ref_t",
        1000,
      )
    : testHydrate({
        status: { type: "active" },
        evener: { activeTurnId: "turn_1" },
        turns: [retryReadTurn(row.heldItems)],
      });
  let model = modelAwaitingRetriedOutput(held);
  if (row.pruneHeld) {
    model = pruneBackgroundHistoryBodies(model);
    // The pruned display hides the row; recorded history still holds it.
    expect(model.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("item_out");
    expect(model.history?.turns.flatMap((turn) => turn.items).map((item) => item.id)).toContain("item_out");
  }

  const readThread = () =>
    testThread({
      status: { type: "active" },
      evener: { activeTurnId: "turn_1" },
      turns: [retryReadTurn(row.readItems)],
    });
  let after: ThreadModel;
  if (row.fallback) {
    const afterFallback =
      row.fallback === "applyReadResponse"
        ? applyReadResponse(model, savedFallbackRead([retriedOutputTurn()]), 2000)
        : applyReadModel(model, hydrateThread(savedFallbackRead([retriedOutputTurn()]), "ref_t", 2000));
    // The saved read may not retire the live wait's chip...
    expect(afterFallback.modelRetry?.delayMs).toBe(0);
    if (row.fallbackAdoptsOutput) {
      // ...but its merge did adopt the post-wake output into held history.
      expect(afterFallback.history?.turns.flatMap((turn) => turn.items).map((item) => item.id)).toContain("item_out");
    }

    const liveRead = liveReadOfRetriedOutput();
    after =
      row.entryPoint === "applyReadResponse"
        ? applyReadResponse(afterFallback, { thread: liveRead }, 3000)
        : applyReadModel(
            afterFallback,
            hydrateThread(
              {
                thread: liveRead,
                bootGeneration: "1",
                epoch: 1,
                snapshot: { incarnation: "inc-1", length: 1 },
              },
              "ref_t",
              3000,
            ),
          );
  } else if (row.entryPoint === "applyReadResponse") {
    after = applyReadResponse(model, { thread: readThread() }, 2000);
  } else {
    after = applyReadModel(
      model,
      hydrateThread(
        {
          thread: readThread(),
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: "inc-1", length: 1 },
        },
        "ref_t",
        2000,
      ),
    );
  }

  expect(after.quotaWaitEndedStamp).toBe(4);
  if (row.outcome === "retired") {
    expect(after.modelRetry).toBeUndefined();
    if (row.checkResumesAt) {
      expect(after.quotaResumesAt).toBeUndefined();
    }
  } else {
    expect(after.modelRetry?.delayMs).toBe(0);
    if (row.checkReceipt) {
      expect(after.modelRetry?.attempt).toBe(1);
      expect(after.modelRetry?.receivedAt).toBe(1600);
    }
  }
});
