import { List } from "lucide-react";
import { useSyncExternalStore } from "react";
import { CloseIcon, IconButton, Menu, OpenIcon } from "../widgets";
import { popOutPane } from "./paneActions";
import { usePaneDocument } from "./paneDocument";
import { getDockviewApi, workspaceStore } from "./workspace";

export function PanelControls({
  paneId,
  closeLabel,
  onClose,
}: {
  paneId: string;
  closeLabel: string;
  onClose: () => void;
}) {
  const detached = usePaneDocument() !== document;
  return (
    <>
      <PanePicker paneId={paneId} />
      {!detached && (
        <IconButton
          label="Pop out"
          size="sm"
          variant="quiet"
          icon={<OpenIcon size={16} />}
          onClick={() => popOutPane(paneId)}
        />
      )}
      <IconButton label={closeLabel} size="sm" variant="quiet" icon={<CloseIcon />} onClick={onClose} />
    </>
  );
}

// Read the actual dock group, including any documents still open behind the agent.
function subscribeGroup(notify: () => void) {
  const api = getDockviewApi();
  const layout = api?.onDidLayoutChange?.(notify);
  const panes = workspaceStore.subscribe(notify);
  return () => {
    layout?.dispose();
    panes();
  };
}
function PanePicker({ paneId }: { paneId: string }) {
  const panels = () => getDockviewApi()?.getPanel(paneId)?.group?.panels ?? [];
  useSyncExternalStore(subscribeGroup, () => JSON.stringify(panels().map((p) => [p.id, p.title])));
  const others = panels().filter((p) => p.id !== paneId);
  if (!others.length) return null;
  return (
    <Menu
      variant="quiet"
      label={`Other open panes (${others.length})`}
      icon={<List size={16} aria-hidden />}
      items={others.map((p) => ({
        id: p.id,
        label: p.title || p.id,
        onSelect: () => workspaceStore.getState().focusPane(p.id),
      }))}
    />
  );
}
