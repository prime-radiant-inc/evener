import { createContext, type RefObject } from "react";
import type { RAIL_BAND_ORDER } from "./liveBands";

// Keep drawer state for this workspace only. No search text or scroll data is
// persisted to the device or shared across windows.
export interface RailPlace {
  query: string;
  band: (typeof RAIL_BAND_ORDER)[number] | null;
  scrollTop: number;
  selected: string | null | undefined;
}

export const RailPlaceContext = createContext<RefObject<RailPlace | null> | null>(null);
