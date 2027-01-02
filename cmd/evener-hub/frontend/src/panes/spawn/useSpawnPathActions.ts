import type {
  AdvancedValues,
  AppwireClientLike,
  LaunchConfigLayer,
  LaunchOption,
  PathValidation,
} from "@evener/appwire-client";
import { collectAdvancedOverrides, hostRequest, isLocalHost, schemaPathKind } from "@evener/appwire-client";
import { useCallback, useEffect, useRef } from "react";
import { withLaunchConfig } from "../../stores/launchConfig";
import { getGlobalLastWorkingDir, setGlobalLastWorkingDir } from "./spawnDefaults";

export interface UseSpawnPathActionsArgs {
  client: AppwireClientLike;
  submittedSource: string;
  remoteLaunch: boolean;
  schemaOptions: LaunchOption[];
  readAdvancedValues: () => AdvancedValues;
  setAdvancedValues: (next: AdvancedValues | ((prev: AdvancedValues) => AdvancedValues)) => void;
  setAdvancedOverrides: (next: LaunchConfigLayer | ((prev: LaunchConfigLayer) => LaunchConfigLayer)) => void;
  setAdvancedErrors: (
    next: Record<string, string> | ((prev: Record<string, string>) => Record<string, string>),
  ) => void;
}

export function useSpawnPathActions({
  client,
  submittedSource,
  remoteLaunch,
  schemaOptions,
  readAdvancedValues,
  setAdvancedValues,
  setAdvancedOverrides,
  setAdvancedErrors,
}: UseSpawnPathActionsArgs) {
  // An EMPTY Go slice marshals as JSON null rather than [] - a hub with no
  // remembered projects. types.gen.ts declares `data: string[]`, so the compiler
  // is no help here; this coalesces so a consumer counting entries never sees
  // null. (The launch-config store does the same for paths/complete.)
  const listRecents = useCallback(
    () => hostRequest(client, submittedSource, "evener/projects/recent", {}).then((r) => r.data ?? []),
    [client, submittedSource],
  );

  // Injected into the pane's path controls (the working directory's directory
  // picker and the advanced panel's path/pathList fields): the widgets derive
  // includeFiles from their own kind, so this just forwards it.
  const complete = useCallback(
    (prefix: string, includeFiles: boolean) =>
      withLaunchConfig(submittedSource, (config) => config.completePaths(prefix, includeFiles)),
    [submittedSource],
  );

  // Path unfolding is host-scoped (component 07b). evener/path/validate answers
  // for the filesystem of the hub it reaches, so a remote target's paths are
  // validated by the SELECTED HOST through evener/host/request - the same
  // authority model the preflight, provider, plugin and model gates follow on
  // this pane, and the reason a directory that exists only on that host neither
  // reads as invalid here nor gets dropped from launchOverrides. Local targets
  // keep the plain call, byte-for-byte.
  // The host the pane is on RIGHT NOW, for async answers issued for an earlier
  // one. Assigned during render, so a switch is visible to a pending response's
  // microtask before the new host's own effects run - a path check answers for
  // the MACHINE that ran it, never for the one the reader moved to.
  const activeHostRef = useRef(submittedSource);
  activeHostRef.current = submittedSource;
  const validatePath = useCallback(
    (path: string, kind: string): Promise<PathValidation> => {
      // `path` is the server-canonicalized spelling, which a pathList add stores
      // in place of the raw input (matching the settings-side pathList field).
      const ask = (host: string) =>
        withLaunchConfig(host, (config) => config.validatePath(path, kind)).then((r) => ({
          valid: r.valid,
          error: r.error,
          path: r.path,
        }));
      // A superseded host's answer must not land: the advanced panel accepts a validation result on FIELD identity
      // alone, and a pathList add goes on its "ok" verdict, so a response issued
      // for host A could still mark - or re-add - an override after the reader
      // switched to host B, which then rides thread/start to a machine that
      // never accepted it. The answer is discarded and the question re-asked of
      // the host selected now, so every consumer acts on an answer for the
      // machine it is about to launch on. Only a switch DURING a request can
      // continue the loop; each round is one real RPC.
      const askSelectedHost = (issuedFor: string): Promise<PathValidation> =>
        ask(issuedFor).then((result) => {
          const current = activeHostRef.current;
          return current === issuedFor ? result : askSelectedHost(current);
        });
      return askSelectedHost(submittedSource);
    },
    [submittedSource],
  );

  // Creating a folder is a WRITE, and evener/dirs/create MkdirAll's it on the
  // filesystem of the hub it reaches. A remote target's path belongs to the
  // SELECTED HOST, so the picker's "New folder" is issued against that host
  // through evener/host/request (component 07b): the folder is created on the
  // machine the launch will use, never here.
  const createDirectory = useCallback(
    (path: string) => withLaunchConfig(submittedSource, (config) => config.createDirectory(path)),
    [submittedSource],
  );

  // A path-kind value's verdict belongs to the TARGET it was judged for, but
  // the record the advanced panel keeps carries no target with it: `invalid`
  // in advancedValues (and its message in advancedErrors) says "this target
  // cannot see this path", which is a fact about one host only. Because the
  // verdict is made at the moment the field's value changes, a later switch of
  // the Host picker leaves it asserting a fact about the wrong host: a path
  // typed while local stays marked "no such file or directory" after a remote
  // source is selected, so collectAdvancedOverrides keeps dropping it from
  // launchOverrides even though the disclosure below says the selected host
  // resolves these paths. Re-validate the stored values whenever
  // the launch target changes - the first run counts, so a remount under a
  // remote target clears a flag a local era left behind - so the flag, the
  // message and the collected overrides always describe the CURRENT target.
  // The write is the same one the panel's own updateScalar makes (values +
  // errors + the collected overrides), so a field the reader is looking at
  // updates in place.
  const pathValidationTarget = useRef<string | null>(null);
  useEffect(() => {
    const previous = pathValidationTarget.current;
    pathValidationTarget.current = submittedSource;
    // Only a target change invalidates a stored verdict; within one target,
    // editing a value is what re-judges it.
    if (previous === submittedSource) return;
    const stored = readAdvancedValues();
    for (const option of schemaOptions) {
      if (!option.pathKind) continue;
      const field = stored[option.wireField];
      if (!field) continue;
      const value = field.value;
      if (typeof value !== "string" || value.trim() === "") continue;
      // Every stored value is re-judged for the new target: a flag this pass
      // must SET is invisible in the record it is reading (the previous
      // target's verdict may have been "valid"), so the pass cannot skip the
      // unflagged ones.
      validatePath(value, schemaPathKind(option.pathKind)).then(
        (result) => {
          // A later edit owns this field now, even if it returned to the same
          // text - and a second target change owns the verdict: its own run has
          // already re-stamped the target this one was registered under, so
          // this response no longer describes the target in front of the
          // reader.
          if (pathValidationTarget.current !== submittedSource) return;
          const current = readAdvancedValues();
          if (current[option.wireField] !== field) return;
          const next: AdvancedValues = { ...current, [option.wireField]: { value, invalid: !result.valid } };
          setAdvancedValues(next);
          setAdvancedOverrides(collectAdvancedOverrides(schemaOptions, next));
          setAdvancedErrors((prev) => ({
            ...prev,
            [option.wireField]: result.valid ? "" : (result.error ?? "invalid path"),
          }));
        },
        // A failing validator never blocks (fail-open), matching the panel.
        () => {},
      );
    }
  }, [
    submittedSource,
    schemaOptions,
    validatePath,
    readAdvancedValues,
    setAdvancedValues,
    setAdvancedOverrides,
    setAdvancedErrors,
  ]);

  const resetPathValidationTarget = useCallback(() => {
    pathValidationTarget.current = null;
  }, []);

  // The seed both picker surfaces open from when no directory is committed yet.
  // It is the CONTROLLER's own last accepted directory, so a remote host's
  // picker must not start there: the picker validates its opening path before
  // showing anything, and a controller path usually does not exist on the other
  // machine, so remote browsing began by refusing a stranger's directory.
  // A remote picker opens from the committed
  // cwd, or the selected host's home when there is none.
  const pickerFallbackDir = isLocalHost(submittedSource) ? getGlobalLastWorkingDir() : "";

  // The dir-picker's "last accepted directory" seed (GLOBAL_LAST_WORKING_DIR_KEY)
  // is the CONTROLLER's own browse history: it seeds this hub's pickers, local
  // ones included. A remote target's cwd belongs to the SELECTED HOST, so
  // recording it would open the next local picker at a path that usually does
  // not exist here.
  const commitLastWorkingDir = useCallback(
    (path: string) => {
      if (!remoteLaunch) setGlobalLastWorkingDir(path);
    },
    [remoteLaunch],
  );

  return {
    listRecents,
    complete,
    validatePath,
    createDirectory,
    pickerFallbackDir,
    commitLastWorkingDir,
    resetPathValidationTarget,
  };
}
