import type { ScheduleJobView } from "@evener/appwire-client";
import { friendlyErrorMessage } from "@evener/appwire-client";
import { useCallback, useEffect, useRef, useState } from "react";
import { useConnectionStore } from "../../stores/connection";

export type SchedulesStatus = "loading" | "ready" | "error";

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
}

const INITIAL_STATE: SchedulesState = {
  jobs: [],
  warnings: [],
  schedulesDir: "",
  status: "loading",
  error: null,
};

export function useSchedules(): UseSchedulesResult {
  const client = useConnectionStore((s) => s.client);
  const isReady = useConnectionStore((s) => s.state === "ready");
  const [state, setState] = useState<SchedulesState>(INITIAL_STATE);
  const [requestSeq, setRequestSeq] = useState(0);
  const generationRef = useRef(0);

  const refresh = useCallback(() => {
    setRequestSeq((seq) => seq + 1);
  }, []);

  // requestSeq is the explicit refresh trigger; its value is not read inside.
  // biome-ignore lint/correctness/useExhaustiveDependencies: requestSeq forces a fresh list RPC when refresh() is called
  useEffect(() => {
    if (!client || !isReady) return;
    const generation = generationRef.current + 1;
    generationRef.current = generation;

    setState((prev) =>
      prev.status === "ready" ? { ...prev, error: null } : { ...prev, status: "loading", error: null },
    );

    void client.request("evener/hub/schedule/list", {}).then(
      (response) => {
        if (generationRef.current !== generation) return;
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
        setState((prev) => ({
          ...prev,
          status: "error",
          error: friendlyErrorMessage(err),
        }));
      },
    );

    return () => {
      generationRef.current += 1;
    };
  }, [client, isReady, requestSeq]);

  return { state, refresh };
}
