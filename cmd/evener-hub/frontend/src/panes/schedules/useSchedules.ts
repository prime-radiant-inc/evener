import type { ScheduleJobView, ScheduleRun } from "@evener/appwire-client";
import {
  ConnectionClosedError,
  friendlyErrorMessage,
  mutationErrorData,
  RequestTimeoutError,
  WireError,
} from "@evener/appwire-client";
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
  refreshing: boolean;
  isReady: boolean;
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

function isNotFoundError(error: unknown): boolean {
  if (!(error instanceof WireError)) return false;
  if (error.evenerErrorInfo === "resourceNotFound") return true;
  return mutationErrorData(error)?.cause === "not_found";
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
  const [refreshing, setRefreshing] = useState(false);
  const [requestSeq, setRequestSeq] = useState(0);
  const generationRef = useRef(0);
  const lastClientRef = useRef(client);

  const refresh = useCallback(() => {
    setRequestSeq((seq) => seq + 1);
  }, []);

  const refreshIfNotFound = useCallback((reqClient: ReturnType<typeof requireClient>, error: unknown) => {
    if (connectionStore.getState().client === reqClient && isNotFoundError(error)) {
      setRequestSeq((seq) => seq + 1);
    }
  }, []);

  const runs = useCallback(async (id: string, limit: number, offset: number): Promise<ScheduleRun[]> => {
    const response = await requireClient().request("evener/hub/schedule/runs", { id, limit, offset });
    return response.runs ?? [];
  }, []);

  const runNow = useCallback(async (id: string): Promise<ScheduleRun> => {
    const reqClient = requireClient();
    let response: Awaited<ReturnType<typeof reqClient.request<"evener/hub/schedule/run_now">>>;
    try {
      response = await reqClient.request("evener/hub/schedule/run_now", { id });
    } catch (err) {
      if (
        connectionStore.getState().client === reqClient &&
        (isNotFoundError(err) || err instanceof RequestTimeoutError || err instanceof ConnectionClosedError)
      ) {
        setRequestSeq((seq) => seq + 1);
      }
      throw err;
    }
    if (connectionStore.getState().client !== reqClient) return response.run;
    generationRef.current += 1;
    setState((prev) => ({
      ...prev,
      jobs: prev.jobs.map((job) => (job.id === id ? { ...job, activeRun: response.run } : job)),
    }));
    setRequestSeq((seq) => seq + 1);
    return response.run;
  }, []);

  const setEnabled = useCallback(
    async (id: string, enabled: boolean): Promise<void> => {
      const reqClient = requireClient();
      try {
        await reqClient.request("evener/hub/schedule/set_enabled", { id, enabled });
      } catch (err) {
        refreshIfNotFound(reqClient, err);
        throw err;
      }
      if (connectionStore.getState().client !== reqClient) return;
      generationRef.current += 1;
      setState((prev) => ({
        ...prev,
        jobs: prev.jobs.map((job) =>
          job.id === id
            ? {
                ...job,
                enabled,
                failStreak: enabled ? 0 : job.failStreak,
              }
            : job,
        ),
      }));
      setRequestSeq((seq) => seq + 1);
    },
    [refreshIfNotFound],
  );

  const deleteJob = useCallback(
    async (id: string): Promise<void> => {
      const reqClient = requireClient();
      try {
        await reqClient.request("evener/hub/schedule/delete", { id });
      } catch (err) {
        refreshIfNotFound(reqClient, err);
        throw err;
      }
      if (connectionStore.getState().client !== reqClient) return;
      generationRef.current += 1;
      setState((prev) => ({
        ...prev,
        jobs: prev.jobs.filter((job) => job.id !== id),
      }));
      setRequestSeq((seq) => seq + 1);
    },
    [refreshIfNotFound],
  );

  // requestSeq is the explicit refresh trigger; its value is not read inside.
  // biome-ignore lint/correctness/useExhaustiveDependencies: requestSeq forces a fresh list RPC when refresh() is called
  useEffect(() => {
    const clientChanged = lastClientRef.current !== null && lastClientRef.current !== client;
    if (clientChanged) {
      lastClientRef.current = client;
      generationRef.current += 1;
      setRefreshing(false);
      setState(INITIAL_STATE);
    }
    if (!client || !isReady) return;
    lastClientRef.current = client;
    const generation = generationRef.current + 1;
    generationRef.current = generation;
    setRefreshing(true);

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
        setRefreshing(false);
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
        setRefreshing(false);
        if (connectionStore.getState().state !== "ready") return;
        setState((prev) => ({
          ...prev,
          status: "error",
          error: friendlyErrorMessage(err),
        }));
      },
    );

    return () => {
      generationRef.current += 1;
      setRefreshing(false);
    };
  }, [client, isReady, requestSeq]);

  useEffect(() => {
    if (!client || !isReady || typeof client.onNotification !== "function") return;
    return client.onNotification((notification) => {
      if (notification.method === "evener/hub/schedule/updated") {
        setRequestSeq((seq) => seq + 1);
      }
    });
  }, [client, isReady]);

  return { state, refreshing, isReady, refresh, runs, runNow, setEnabled, deleteJob };
}
