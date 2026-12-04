// A quiet control that opens a caller-bound file reference in a read-only doc
// pane beside the session; unserved paths never reach it.
// openDocBeside owns source validation and retained-document routing.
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

export function FileOpenBesideButton({
  reference,
  sessionRef,
  sourcePaneId,
}: {
  reference: FileReference;
  sessionRef: string;
  sourcePaneId?: string;
}) {
  const context = useOptionalTranscriptRenderContext();
  const owner = sourcePaneId ?? context?.sourcePaneId;
  if (owner === undefined) return null;
  const name = `Open beside: ${reference.path}`;
  return (
    <OpenButton label={name} onClick={() => openDocBeside({ session: sessionRef, reference, sourcePaneId: owner })} />
  );
}
