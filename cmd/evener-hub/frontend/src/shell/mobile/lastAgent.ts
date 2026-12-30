import { createContext } from "react";
import type { NavigationStoreState } from "../../stores/navigation/store";

// Drawer-only shortcut. Navigation still resolves current ownership from
// the public session ref. No pane, owner or transcript is resurrected here.
export interface LastAgent {
  ref: string;
  label: string;
  root: string;
  rootRef: string;
  generation: NavigationStoreState["clientGenerationID"];
}
export const LastAgentContext = createContext<{
  resume: LastAgent | null;
  selectedRoot?: string;
} | null>(null);
