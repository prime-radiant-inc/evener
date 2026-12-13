import { useEffect } from "react";
import { serveInspections } from "./runner";

export function HTMLDebugClient({ sessionRef }: { sessionRef: string }) {
  useEffect(() => {
    const controller = new AbortController();
    void serveInspections(sessionRef, controller.signal);
    return () => controller.abort();
  }, [sessionRef]);
  return null;
}
