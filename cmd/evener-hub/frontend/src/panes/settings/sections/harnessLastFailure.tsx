import type { HarnessDiagnostic } from "@evener/appwire-client";
import { formatAbsoluteTime, ShellCommandBlock } from "../../../widgets";

// HarnessLastFailure shows the Summary-tier record of a harness's latest failed
// launch. It reads the row's wire fields only and never changes the row's
// connection result or actions.
export function HarnessLastFailure({
  hostName,
  id,
  failure,
}: {
  hostName: string;
  id: string;
  failure: HarnessDiagnostic;
}) {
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
    </div>
  );
}
