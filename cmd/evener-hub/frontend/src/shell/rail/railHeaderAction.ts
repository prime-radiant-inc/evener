import { createContext, type ReactNode, useContext } from "react";

// Hands StackHost's tablet Board toggle into the rail slot without creating an
// eager import edge from StackHost or the lazy rail barrel into Rail.tsx.
const RailHeaderActionContext = createContext<ReactNode>(null);

export const RailHeaderActionProvider = RailHeaderActionContext.Provider;

export function useRailHeaderAction(): ReactNode {
  return useContext(RailHeaderActionContext);
}

// Suppresses Rail's in-list New session button and native createButton bridge
// when an external Duo edge gutter owns New session instead.
const RailCreateActionContext = createContext<boolean>(false);

export const RailCreateActionProvider = RailCreateActionContext.Provider;

export function useHideRailCreateAction(): boolean {
  return useContext(RailCreateActionContext);
}
