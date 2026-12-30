import { CloseIcon, IconButton } from "../widgets";
import { usePaneDocument } from "./paneDocument";

// Dockview supplies the picker, pop out and close controls on docked tabs.
export function PanelControls({ closeLabel, onClose }: { closeLabel: string; onClose: () => void }) {
  if (usePaneDocument() === document) return null;
  return <IconButton label={closeLabel} size="sm" variant="quiet" icon={<CloseIcon />} onClick={onClose} />;
}
