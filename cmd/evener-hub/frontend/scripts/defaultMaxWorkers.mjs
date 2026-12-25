import os from "node:os";

const MAX_WORKERS_CAP = 4;
const MIN_VM_THREADS_WORKERS = 2;
const LOAD_PATTERN = /^(?:\d+\.?\d*|\.\d+)$/;

// defaultMaxWorkers sizes Vitest's worker pool from the host's spare capacity
// when Vitest is invoked directly without --maxWorkers (such as a bare
// `npx vitest run`), matching scripts/lib/load-aware-workers.sh and
// vitest_run_args in scripts/lib/gate-budgets.sh:
//   clamp(cores - ceil(load1), 2, 4)
// Unknown inputs fall back to the ceiling rather than zero, LOAD_AWARE_LOAD1
// overrides the 1-minute load average when set, and the floor stays at two so
// Vitest's vmThreads pool never shares one VM context across files.
export function defaultMaxWorkers({
  cores = os.availableParallelism(),
  load1 = os.loadavg()[0],
  env = process.env,
} = {}) {
  const effectiveLoad = Object.hasOwn(env, "LOAD_AWARE_LOAD1")
    ? parseLoadOverride(env.LOAD_AWARE_LOAD1)
    : validLoad(load1);
  if (!Number.isInteger(cores) || cores < 1 || effectiveLoad === undefined) {
    return MAX_WORKERS_CAP;
  }
  const spare = cores - Math.ceil(effectiveLoad);
  return Math.max(MIN_VM_THREADS_WORKERS, Math.min(MAX_WORKERS_CAP, spare));
}

function parseLoadOverride(raw) {
  if (typeof raw !== "string" || !LOAD_PATTERN.test(raw)) return undefined;
  return validLoad(Number(raw));
}

function validLoad(value) {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : undefined;
}
