const WHEEL_STEP = 900;
// One item-level row is usually far shorter than a whole-turn row was, so a
// single 900px step can land in a run of short rows (tool calls, steering)
// between the tall replies. The hunt costs up to this budget only when the
// reader never reaches one; the assertions that follow are unchanged.
const REPOSITION_BUDGET_MS = 30000;
const REPOSITION_ATTEMPT_TIMEOUT_MS = 5000;
const REPOSITION_ATTEMPTS = 10;

// `readInsideTallEntry` repositions the source reader with a native wheel
// before measuring interruption and reflow behavior. An upward wheel needs a
// full step of room to apply; a reader closer to the top than that clamps at
// the boundary and leaves the reading line at the entry's edge. So a
// repositioning wheel always points at the end that has room.
export function readerWheelDelta({ scrollTop }) {
  return scrollTop < WHEEL_STEP ? WHEEL_STEP : -WHEEL_STEP;
}

// A stateless wheel reverses direction as soon as one step leaves less than a
// step of room, so a reader in a run of short rows above the tall reply
// ping-pongs between two offsets. This stepper keeps one direction until the
// reader reaches the boundary it was heading for, then sweeps back.
export function createReaderWheelStepper() {
  let direction = -1;
  return ({ scrollTop, scrollHeight, clientHeight }) => {
    if (direction < 0 && scrollTop < WHEEL_STEP) {
      direction = 1;
    } else if (
      direction > 0 &&
      Number.isFinite(scrollHeight) &&
      Number.isFinite(clientHeight) &&
      scrollHeight - clientHeight - scrollTop < WHEEL_STEP
    ) {
      direction = -1;
    }
    return direction * WHEEL_STEP;
  };
}

// A re-render can reset the preserved scroll offset while a gesture lands,
// swallowing the wheel or the sample that follows it. Retry the whole gesture
// inside one budget, so a swallowed gesture costs an attempt rather than the
// precondition, and a page that never answers fails within the budget instead
// of once per attempt. Each stage samples the smaller of the per-attempt cap
// and the budget that remains immediately before every wait and dispatch it
// runs; that sample is a HARD cap, so a load-widened tripwire cannot stretch
// one stage past the retry budget.
export async function repositionReader({
  wheel,
  tallEntry,
  budgetMs = REPOSITION_BUDGET_MS,
  attemptTimeoutMs = REPOSITION_ATTEMPT_TIMEOUT_MS,
  attempts = REPOSITION_ATTEMPTS,
  now = Date.now,
}) {
  const deadline = now() + budgetMs;
  const remaining = () => Math.max(1, Math.min(attemptTimeoutMs, deadline - now()));
  let lastError;
  for (let attempt = 1; attempt <= attempts; attempt++) {
    if (attempt > 1 && now() >= deadline) break;
    try {
      await wheel(remaining);
      return await tallEntry(remaining, attempt);
    } catch (error) {
      // A missed gesture can clear once the re-render settles. A violated
      // input guarantee cannot, so it fails the guard without another attempt.
      if (error?.code === "ERR_ASSERTION") throw error;
      lastError = error;
    }
  }
  throw lastError;
}
