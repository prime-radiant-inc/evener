import type { ScheduleJobView, ScheduleRun } from "@evener/appwire-client";
import { friendlyErrorMessage, mutationErrorData, WireError } from "@evener/appwire-client";
import { useCallback, useEffect, useRef, useState } from "react";
import { connectionStore, useConnectionStore } from "../../stores/connection";

const CODE_CONFLICT = -32013;

export type SchedulesStatus = "loading" | "ready" | "error";

export type RunNowRefusalCause = "active_run" | "target_busy";

export interface SchedulesState {
  jobs: ScheduleJobView[];
  warnings: string[];
  schedulesDir: string;
  status: SchedulesStatus;
  error: string | null;
}

export interface UseSchedulesResult {
  state: SchedulesState;
  refresh(): void;
  runs(id: string, limit: number, offset: number): Promise<ScheduleRun[]>;
  runNow(id: string): Promise<ScheduleRun>;
  setEnabled(id: string, enabled: boolean): Promise<void>;
  deleteJob(id: string): Promise<void>;
}

const INITIAL_STATE: SchedulesState = {
  jobs: [],
  warnings: [],
  schedulesDir: "",
  status: "loading",
  error: null,
};

/** Classifies typed hub refusals for evener/hub/schedule/run_now by wire code
 * and structured cause (schedule_routes.go), never by message phrasing. */
export function runNowRefusalCause(error: unknown): RunNowRefusalCause | null {
  if (!(error instanceof WireError)) return null;
  if (error.code !== CODE_CONFLICT && error.evenerErrorInfo !== "conflict") return null;
  const cause = mutationErrorData(error)?.cause;
  if (cause === "active_run" || cause === "target_busy") return cause;
  return null;
}

function requireClient() {
  const client = connectionStore.getState().client;
  if (!client) {
    throw new Error("Schedules: no client connected; call connectionStore.getState().connect(client) first");
  }
  return client;
}

export function useSchedules(): UseSchedulesResult {
  const client = useConnectionStore((s) => s.client);
  const isReady = useConnectionStore((s) => s.state === "ready");
  const [state, setState] = useState<SchedulesState>(INITIAL_STATE);
  const [requestSeq, setRequestSeq] = useState(0);
  const generationRef = useRef(0);
  const listInFlightRef = useRef(false);
  const lastClientRef = useRef(client);

  const refresh = useCallback(() => {
    setRequestSeq((seq) => seq + 1);
  }, []);

  const runs = useCallback(async (id: string, limit: number, offset: number): Promise<ScheduleRun[]> => {
    const response = await requireClient().request("evener/hub/schedule/runs", { id, limit, offset });
    return response.runs ?? [];
  }, []);

  const runNow = useCallback(async (id: string): Promise<ScheduleRun> => {
    const reqClient = requireClient();
    const response = await reqClient.request("evener/hub/schedule/run_now", { id });
    if (connectionStore.getState().client !== reqClient) return response.run;
    const invalidatedList = listInFlightRef.current;
    listInFlightRef.current = false;
    generationRef.current += 1;
    setState((prev) => ({
      ...prev,
      jobs: prev.jobs.map((job) => (job.id === id ? { ...job, activeRun: response.run } : job)),
    }));
    if (invalidatedList) setRequestSeq((seq) => seq + 1);
    return response.run;
  }, []);

  const setEnabled = useCallback(async (id: string, enabled: boolean): Promise<void> => {
    const reqClient = requireClient();
    await reqClient.request("evener/hub/schedule/set_enabled", { id, enabled });
    if (connectionStore.getState().client !== reqClient) return;
    const invalidatedList = listInFlightRef.current;
    listInFlightRef.current = false;
    generationRef.current += 1;
    setState((prev) => ({
      ...prev,
      jobs: prev.jobs.map((job) =>
        job.id === id
          ? {
              ...job,
              enabled,
              pausedBy: enabled ? "" : "user",
              failStreak: enabled ? 0 : job.failStreak,
              repairError: enabled ? "" : job.repairError,
            }
          : job,
      ),
    }));
    if (invalidatedList) setRequestSeq((seq) => seq + 1);
  }, []);

  const deleteJob = useCallback(async (id: string): Promise<void> => {
    const reqClient = requireClient();
    await reqClient.request("evener/hub/schedule/delete", { id });
    if (connectionStore.getState().client !== reqClient) return;
    const invalidatedList = listInFlightRef.current;
    listInFlightRef.current = false;
    generationRef.current += 1;
    setState((prev) => ({
      ...prev,
      jobs: prev.jobs.filter((job) => job.id !== id),
    }));
    if (invalidatedList) setRequestSeq((seq) => seq + 1);
  }, []);

  // requestSeq is the explicit refresh trigger; its value is not read inside.
  // biome-ignore lint/correctness/useExhaustiveDependencies: requestSeq forces a fresh list RPC when refresh() is called
  useEffect(() => {
    if (!client || !isReady) return;
    const clientChanged = lastClientRef.current !== null && lastClientRef.current !== client;
    lastClientRef.current = client;
    const generation = generationRef.current + 1;
    generationRef.current = generation;
    listInFlightRef.current = true;

    setState((prev) =>
      clientChanged
        ? INITIAL_STATE
        : prev.status === "ready"
          ? { ...prev, error: null }
          : { ...prev, status: "loading", error: null },
    );

    void client.request("evener/hub/schedule/list", {}).then(
      (response) => {
        if (generationRef.current !== generation) return;
        listInFlightRef.current = false;
        setState({
          jobs: response.jobs ?? [],
          warnings: response.warnings ?? [],
          schedulesDir: response.schedulesDir ?? "",
          status: "ready",
          error: null,
        });
      },
      (err: unknown) => {
        if (generationRef.current !== generation) return;
        listInFlightRef.current = false;
        setState((prev) => ({
          ...prev,
          status: "error",
          error: friendlyErrorMessage(err),
        }));
      },
    );

    return () => {
      generationRef.current += 1;
      listInFlightRef.current = false;
    };
  }, [client, isReady, requestSeq]);

  return { state, refresh, runs, runNow, setEnabled, deleteJob };
}
