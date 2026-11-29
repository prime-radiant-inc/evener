import { createContext, useContext } from "react";

// Provides an unclipped overlay host inside AppShell's .shell (outside
// .content's overflow-x: clip and before CommandPalette) so mobile Overview
// and its fixed edge gutter escape .content clipping while staying beneath
// CommandPalette and ToastRegion.
const MobileOverlayPortalContext = createContext<HTMLElement | null>(null);

export const MobileOverlayPortalProvider = MobileOverlayPortalContext.Provider;

export function useMobileOverlayPortalHost(): HTMLElement | null {
  return useContext(MobileOverlayPortalContext);
}
