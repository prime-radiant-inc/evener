import { createContext } from "react";

// The active conversation supplies the action and owns focus restoration.
// The shell supplies a stable target outside the resizing dock.
export const OverviewToggleHost = createContext<HTMLDivElement | null>(null);
