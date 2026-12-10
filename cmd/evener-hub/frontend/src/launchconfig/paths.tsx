// The cross-pane home for the launch-config option machinery both rendering
// surfaces (settings' launchShared section and the spawn pane's advanced
// panel) share: the browsable-path-kind vocabulary and the path picker's
// helper pair. Spawn and settings render these options through this module
// rather than either pane owning it, so a path field browses identically from
// either surface. The surfaces' own kind-to-control switches deliberately
// stay per-side: their label conventions, empty-choice markers, and boolean
// mechanics are surface conventions that differ between the two panes.

import type { PathValidateResponse } from "@evener/appwire-client";
import { directoryActions, extensionsStore } from "../stores/extensions";
import { type DirectoryActions, PathField, type PathFieldKind, type PathFieldProps } from "../widgets";

// The schema's pathKind vocabulary (cmd/evener-hub/internal/launchconfig/
// schema.go's LaunchPathKind) is wider than PathField's: "command" names an
// executable off PATH and "" names nothing browsable, so only the three
// filesystem kinds get a picker. undefined here means "render a plain input".
const BROWSABLE_PATH_KINDS: Record<string, PathFieldKind> = {
  dir: "dir",
  file: "file",
  outputFile: "outputFile",
};

export function browsablePathKind(pathKind: string | undefined): PathFieldKind | undefined {
  return BROWSABLE_PATH_KINDS[pathKind ?? ""];
}

/** LaunchFormPaths is the path picker's helper pair (component 07b): the
 * directory validate/create actions AND the completion loader. A host-scoped
 * pane passes the gateway bound to ITS selected host, so browsing lists that
 * host's own filesystem; a pane with per-launch closures (the spawn form's
 * injected validatePath/createDirectory/complete) composes the same shape
 * from them. Omitted, the controller's helpers are used. */
export interface LaunchFormPaths {
  directory: DirectoryActions;
  complete: (prefix: string, includeFiles: boolean) => Promise<string[]>;
}

/** controllerLaunchFormPaths is the default binding: the controller's own
 * extensions store (whose path helpers are the launch-config gateway's own).
 * It is what an unscoped caller - a direct LaunchConfigForm render, or a pane
 * that has not been host-scoped - still gets, byte-for-byte. */
export const controllerLaunchFormPaths: LaunchFormPaths = {
  directory: directoryActions,
  complete: (prefix, includeFiles) => extensionsStore.getState().completePaths(prefix, includeFiles),
};

/** Any store whose state carries the three path helpers the picker needs:
 * a LaunchConfigStore, or a host-scoped extensions store that fronts the
 * same launch-config gateway (both satisfy this structurally). */
export interface PathPickerStore {
  getState(): {
    validatePath(path: string, kind: string): Promise<PathValidateResponse>;
    createDirectory(path: string): Promise<void>;
    completePaths(prefix: string, includeFiles: boolean): Promise<string[]>;
  };
}

/** Binds the form's path picker to a store's own path helpers (component 07b). */
export const launchFormPaths = (store: PathPickerStore): LaunchFormPaths => ({
  directory: {
    validatePath: (path, kind) => store.getState().validatePath(path, kind),
    createDirectory: (path) => store.getState().createDirectory(path),
  },
  complete: (prefix, includeFiles) => store.getState().completePaths(prefix, includeFiles),
});

/** A PathField whose two filesystem helpers come from one LaunchFormPaths pair,
 * which every launch, collection, marketplace, and directory-list form already
 * holds. The kind still decides whether the directory actions are consulted. */
export function PathFieldWithPaths({
  paths,
  ...props
}: Omit<PathFieldProps, "directory" | "complete"> & { paths: LaunchFormPaths }) {
  return <PathField directory={paths.directory} complete={paths.complete} {...props} />;
}
