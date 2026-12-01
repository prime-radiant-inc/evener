// The "open beside" affordance for a file-referencing tool card (floor §3.7,
// presweep D1). A small quiet control that opens the referenced file in a
// read-only doc pane beside the session (PIN-A - see the routing note below).
// The path binds to the first served root that contains it - cwd, retained
// artifacts, or scratch (bindServedPath); unserved paths earn no affordance.
//
// Routing note: this delegates to panes/doc/openDoc.ts so filename actions use
// the same source validation, retained binding, and real openBeside path as all
// other document producers.
import { bindServedPath, type FileReference, type ServedRoots } from "@evener/appwire-client/docContent";
import { useOptionalTranscriptRenderContext } from "../../../transcriptDisplay/renderContext";
import { OpenButton } from "../../../widgets";
import { openDocBeside } from "../../doc/openDoc";

// One binding shared by the control's presence check and its pane open.
export function fileBesideReference(
  filePath: string | undefined,
  cwd: string | undefined,
  served?: ServedRoots,
): FileReference | undefined {
  if (filePath === undefined || cwd === undefined || cwd === "") return undefined;
  return bindServedPath(filePath, cwd, served);
}

function FileOpenBesideButtonBody({
  absPath,
  sessionRef,
  sourcePaneId,
  cwd,
  served,
}: {
  absPath: string;
  sessionRef: string;
  sourcePaneId: string;
  cwd?: string;
  served?: ServedRoots;
}) {
  const reference = fileBesideReference(absPath, cwd, served);
  if (reference === undefined) return null; // outside every served root / not hydrated yet
  // "Open beside" stays a literal, contiguous prefix (not "Open <path>
  // beside") so every existing /open beside/i query - ToolCallItem.test.tsx's
  // own affordance tests among them - still finds this control unchanged;
  // the path is appended for the same specificity the old dynamic title had.
  const name = `Open beside: ${reference.path}`;
  return <OpenButton label={name} onClick={() => openDocBeside({ session: sessionRef, reference, sourcePaneId })} />;
}

export function FileOpenBesideButton({
  absPath,
  sessionRef,
  cwd,
  served,
  sourcePaneId,
}: {
  absPath: string;
  sessionRef: string;
  cwd?: string;
  served?: ServedRoots;
  sourcePaneId?: string;
}) {
  const context = useOptionalTranscriptRenderContext();
  const owner = sourcePaneId ?? context?.sourcePaneId;
  if (owner === undefined) return null;
  return (
    <FileOpenBesideButtonBody
      absPath={absPath}
      sessionRef={sessionRef}
      sourcePaneId={owner}
      cwd={cwd ?? context?.thread?.cwd}
      served={served}
    />
  );
}
