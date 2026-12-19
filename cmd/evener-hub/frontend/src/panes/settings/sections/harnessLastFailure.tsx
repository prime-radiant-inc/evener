import { type AppwireClientLike, type HarnessDiagnostic, hostRequest } from "@evener/appwire-client";
import { useEffect, useRef, useState } from "react";
import { CodeBlock, Disclosure, formatAbsoluteTime, InlineNotice, Loader, ShellCommandBlock } from "../../../widgets";

type OutputRead = { state: "loading" | "unavailable" | "cleared" } | { state: "ready"; text: string };

// HarnessLastFailure shows the Summary-tier record of a harness's latest failed
// launch. It reads the row's wire fields only and never changes the row's
// connection result or actions. Its owner keys it by the failure, so the
// component remounts when a poll delivers a different failure. Until that
// poll, up to one poll interval, expanded output can belong to a failure newer
// than the summary shown beside it. A ready reply is reused until the
// component remounts; any other outcome is read again on the next expand.
export function HarnessLastFailure({
  client,
  host,
  hostName,
  id,
  failure,
}: {
  client: AppwireClientLike;
  host: string;
  hostName: string;
  id: string;
  failure: HarnessDiagnostic;
}) {
  const [open, setOpen] = useState(false);
  const [output, setOutput] = useState<OutputRead | null>(null);
  const seq = useRef(0);
  useEffect(
    () => () => {
      ++seq.current;
    },
    [],
  );
  const readOutput = async () => {
    const ticket = ++seq.current;
    setOutput({ state: "loading" });
    try {
      const reply = await hostRequest(client, host, "evener/harness/diagnostic", { id });
      if (ticket !== seq.current) return;
      setOutput(reply.diagnostic ? { state: "ready", text: reply.text ?? "" } : { state: "cleared" });
    } catch {
      if (ticket !== seq.current) return;
      setOutput({ state: "unavailable" });
    }
  };
  const changeOpen = (next: boolean) => {
    setOpen(next);
    if (next && output?.state !== "ready") void readOutput();
  };
  return (
    <div data-last-failure={failure.class}>
      <div>
        Latest failed launch
        {failure.time ? (
          <>
            {" "}
            at <span data-last-failure-time>{formatAbsoluteTime(failure.time)}</span>
          </>
        ) : null}
      </div>
      <div>
        Launched by {failure.launcher}
        {failure.workingDir && (
          <>
            {" "}
            in <code>{failure.workingDir}</code>
          </>
        )}
      </div>
      <div data-last-failure-headline>{failure.headline}</div>
      <div data-last-failure-next-step>{failure.nextStep}</div>
      <div data-doctor-command>
        To see the full report, run this on {hostName}:
        <ShellCommandBlock command={`evener doctor harnesses --harness ${id}`} />
      </div>
      <Disclosure summary="Harness output" open={open} onOpenChange={changeOpen} data-testid={`harness-output-${id}`}>
        {output && (
          <div data-diagnostic-state={output.state}>
            {output.state === "loading" && <Loader label="Reading harness output" />}
            {output.state === "unavailable" && (
              <InlineNotice tone="danger">
                The host could not read this harness output. Collapse and expand it to try again.
              </InlineNotice>
            )}
            {output.state === "cleared" && (
              <InlineNotice>A later launch succeeded, so this failure is no longer recorded.</InlineNotice>
            )}
            {output.state === "ready" && <CodeBlock text={output.text} copyLabel="Copy diagnostics" fold={false} />}
          </div>
        )}
      </Disclosure>
    </div>
  );
}
