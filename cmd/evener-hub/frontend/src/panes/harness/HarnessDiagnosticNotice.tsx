import type { HarnessDiagnostic } from "@evener/appwire-client";
import { useState } from "react";
import { CodeBlock, Disclosure, InlineNotice } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import styles from "./harnessDiagnosticNotice.module.css";

const CLASS = {
  report: requireClass(styles.report, "harnessDiagnosticNotice.module.css", "report"),
};

// HarnessDiagnosticNotice explains why a harness launch failed: the headline
// and next step always show, and the hub-rendered report (the same text
// Settings shows) stays behind a closed disclosure because it can carry the
// harness's own output.
export function HarnessDiagnosticNotice({
  diagnostic,
  text,
  "data-testid": testId,
}: {
  diagnostic: HarnessDiagnostic;
  text: string;
  "data-testid"?: string;
}) {
  const [open, setOpen] = useState(false);
  return (
    <InlineNotice tone="danger" live="alert" title={diagnostic.headline} data-testid={testId}>
      <p>{diagnostic.nextStep}</p>
      {text !== "" && (
        <Disclosure summary="Diagnostics" open={open} onOpenChange={setOpen}>
          <div className={CLASS.report} data-testid="harness-diagnostic-report">
            <CodeBlock text={text} copyLabel="Copy diagnostics" fold={false} />
          </div>
        </Disclosure>
      )}
    </InlineNotice>
  );
}
