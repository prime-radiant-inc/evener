// LaunchConfigForm is the top-level rendering half of the LaunchConfigControls
// port (Appendix B): given an already-loaded schema/current layer, it owns
// the in-memory LaunchFormState, dispatches each supported option to its
// field renderer (fields.tsx / collectionFields.tsx), and runs the
// validate -> collect -> save sequence + the shared "Saved at {time}" /
// "Error: {message}" status-line behavior (self-clears after 5s unless it's
// an Error) used identically by both launchServer.tsx and project.tsx.
//
// Deliberately does NOT own: the initial schema()/getLayer() load sequence
// (2-state vs 3-state loading contract differs between the 2 pages - see
// launchServer.tsx/project.tsx), or the diagnostics panel (launchServer-only,
// rendered from resolve()/setLayer()'s own returned diagnostics, which this
// component exposes via onSaved rather than rendering itself).
//
// It DOES own the host boundary: `current` and `onSave` both describe the host
// selected now, and this form is handed a new host - or a re-registered one -
// without being unmounted, so the draft is reseeded whenever the per-host store
// INSTANCE behind it changes (see `draftOwner` and the seeding below).

import {
  asEnvObjects,
  asMcpList,
  asStringList,
  buildFormState,
  collectConfig,
  globalDefaultHint,
  groupOptions,
  inactivePromptDependent,
  inheritedItems,
  isCollectionKind,
  isPromptCompositeWireField,
  type LaunchConfigLayer,
  type LaunchConfigLayerName,
  type LaunchConfigResolved,
  type LaunchFormState,
  type LaunchOption,
  type MCPServerSpec,
  matchesEnvCredentialError,
  optionSupportsLayer,
  type PathValidateResponse,
  PROMPT_COMPOSITE_SPECS,
  PROMPT_DEPENDENT_WIRE_FIELDS,
  resolvedValue,
  sameJsonValue,
  schemaPathKind,
} from "@evener/appwire-client";
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Button, Eyebrow, formatAbsoluteTime, InlineNotice, useToasts } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { editorDrafts } from "../editorDrafts";
import { EnvMapField, McpServerListField, ModelListField, PathListField } from "./collectionFields";
import { type LaunchFormPaths, PromptCompositeField, ScalarField } from "./fields";
import styles from "./LaunchConfigForm.module.css";

const CLASS = {
  root: requireClass(styles.root, "LaunchConfigForm.module.css", "root"),
  group: requireClass(styles.group, "LaunchConfigForm.module.css", "group"),
  groupHeader: requireClass(styles.groupHeader, "LaunchConfigForm.module.css", "groupHeader"),
  field: requireClass(styles.field, "LaunchConfigForm.module.css", "field"),
  actions: requireClass(styles.actions, "LaunchConfigForm.module.css", "actions"),
  status: requireClass(styles.status, "LaunchConfigForm.module.css", "status"),
};

const STATUS_CLEAR_MS = 5000;

export interface LaunchConfigFormProps {
  options: LaunchOption[];
  layer: LaunchConfigLayerName;
  current: LaunchConfigLayer;
  /** The (separately-fetched) global layer, project-layer callers only -
   * drives the inline "default: {value}" hints. */
  globalDefaults?: LaunchConfigLayer;
  /** The effective layer of the caller's launch/resolve for this cwd
   * (undefined until it lands or after it fails): unset fields whose empty
   * marker is the generic one prepend their entry here - "high (default)",
   * "true (use global default)". */
  resolvedDefaults?: LaunchConfigLayer;
  successToast: string;
  validatePath: (path: string, kind: string) => Promise<PathValidateResponse>;
  /** The browse-assisted path fields' helpers for the host whose layer is being
   * edited (component 07b). A host-scoped pane passes the store bound to its
   * selected host; omitted = the controller's own helpers (today's behavior). */
  paths?: LaunchFormPaths;
  /** The host whose own model catalog the modelPicker/modelList fields offer
   * (component 07b). Omitted = the local hub, so a direct render is today's. */
  host?: string;
  /** The per-host store instance the parent resolved for this host. The form's
   * draft BELONGS to that instance, not to the host's name: a host removed and
   * re-added under the same name is a different registration, whose instance
   * (stores/launchConfig.ts's hostEntry) carries a different `current`,
   * `onSave` and `paths`, so a draft typed for the old registration is reseeded
   * rather than written to the new one. A caller with no instance to hand over
   * (a direct render, a test) keeps the host name as the owner. */
  draftOwner?: object;
  projectPath?: string;
  onSave: (config: LaunchConfigLayer) => Promise<LaunchConfigResolved>;
  onSaved?: (resolved: LaunchConfigResolved) => void;
}

/** The save status line: `kind` is rendered as `data-state`; a saved status
 * self-clears, an error stays until the next save. */
interface SaveStatus {
  kind: "saved" | "error";
  text: string;
}

function formatSavedAt(): string {
  return `Saved at ${formatAbsoluteTime(Date.now(), { format: "localeTime" })}`;
}

/** sameLayer answers whether two layers carry the same content. A re-read of
 * the same owner's layer is a new OBJECT every time, so a content comparison is
 * what tells a real change from a fresh copy of the same values. A layer's
 * fields hold JSON scalars, string lists and plain maps/objects. */
function sameLayer(left: LaunchConfigLayer, right: LaunchConfigLayer): boolean {
  return sameJsonValue(left, right);
}

export function LaunchConfigForm({
  options,
  layer,
  current,
  globalDefaults,
  resolvedDefaults,
  successToast,
  validatePath,
  paths,
  host,
  draftOwner,
  projectPath,
  onSave,
  onSaved,
}: LaunchConfigFormProps) {
  const supportedOptions = useMemo(() => options.filter((opt) => optionSupportsLayer(opt, layer)), [options, layer]);
  // `seed` names what the draft currently belongs to: the owner (the per-host
  // store instance, or the host name for a caller that has no instance), the
  // `current` it was built from, and the built form state itself. Keeping the
  // built baseline lets an UNTOUCHED draft be told from an edited one by object
  // identity alone - every edit publishes a new LaunchFormState - without
  // re-deriving the baseline on every render.
  const drafts = editorDrafts(draftOwner)?.defaults;
  const scope = projectPath ?? layer;
  const cached = drafts?.get(scope);
  const [seed, setSeed] = useState<{
    owner: object | string | undefined;
    current: LaunchConfigLayer;
    baseline: LaunchFormState;
  }>(() => {
    const baseline = buildFormState(supportedOptions, current);
    return { owner: drafts ?? draftOwner ?? host, current, baseline };
  });
  const [state, setState] = useState<LaunchFormState>(cached?.state ?? seed.baseline);
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  // Whether the host's values moved under an EDITED draft: the draft stays
  // (it is the user's), and this is what says so instead of leaving a later
  // Save to overwrite the newer values in silence.
  const [conflict, setConflict] = useState(() => !!cached && (cached.conflict || !sameLayer(cached.current, current)));

  // The draft belongs to ONE per-host store instance. A host-scoped parent
  // hands this form a different instance - with it a different `current`, a
  // different `onSave` and a different `paths` - while it stays mounted (the
  // frame above a real pane remounts the body on a switch, and this form's own
  // contract has to hold on its own too), and a re-registration under the same
  // NAME does the same: stores/launchConfig.ts builds a new instance for the new
  // registration. A draft seeded once would then be shown as the new
  // registration's settings and submitted to it by Save.
  //
  // Reseeded DURING render rather than from an effect, which is what makes the
  // commit that carries the new owner the first one that renders it: an effect
  // lands after that commit is painted, leaving a frame in which the old
  // registration's values stand under the new one. Reset on the OWNER and not on
  // `current`: a same-host re-read (a refetch, a reconnect) brings a
  // referentially new `current` from the SAME instance and must not throw away
  // what is being typed. The host NAME alone is not the owner either - it is
  // unchanged across a re-registration - so a caller that has the instance hands
  // it over, and one that does not keeps today's name-keyed behavior.
  const owner: object | string | undefined = drafts ?? draftOwner ?? host;
  const [status, setSaveStatus] = useState<SaveStatus | null>(null);
  const [busy, setBusy] = useState(false);
  const clearTimerRef = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const toast = useToasts();
  if (seed.owner !== owner) {
    const baseline = buildFormState(supportedOptions, current);
    setSeed({ owner, current, baseline });
    setState(cached?.state ?? baseline);
    setFieldErrors({});
    setSaveStatus(null);
    setConflict(!!cached && (cached.conflict || !sameLayer(cached.current, current)));
  } else if (seed.current !== current) {
    // A same-owner re-read: the pane refreshed this host's layer while the form
    // stayed mounted. When the host's values did not actually move - every read
    // hands back a fresh object even of identical content - only the recorded
    // baseline moves forward. When they DID move, an untouched draft follows the
    // host and an edited one stays the user's, with the change reported beside
    // the form rather than applied over what they typed.
    if (sameLayer(seed.current, current)) {
      setSeed({ owner, current, baseline: seed.baseline });
    } else if (state === seed.baseline || sameJsonValue(state, seed.baseline)) {
      const baseline = buildFormState(supportedOptions, current);
      setSeed({ owner, current, baseline });
      setState(baseline);
      setConflict(false);
    } else {
      const baseline = buildFormState(supportedOptions, current);
      setSeed({ owner, current, baseline });
      setConflict(!sameJsonValue(state, baseline));
    }
  }

  const dirty = state !== seed.baseline && !sameJsonValue(state, seed.baseline);
  useLayoutEffect(() => {
    if (!drafts) return;
    if (dirty) drafts.set(scope, { state, current, conflict });
    else drafts.delete(scope);
  }, [drafts, scope, state, current, conflict, dirty]);

  /** adoptHostValues drops the draft and shows the host's newest values, the
   * user's own choice from the conflict notice. */
  function adoptHostValues(): void {
    const baseline = seed.baseline;
    setState(baseline);
    setFieldErrors({});
    setSaveStatus(null);
    setSeed({ owner, current: seed.current, baseline });
    setConflict(false);
  }

  // The draft swap above drops the status line, so the self-clear timer it armed
  // has nothing left to clear - and this is where that teardown lives, not in
  // the render-phase reseed. A render is not a place for a side effect: React
  // double-invokes it under StrictMode and may discard a pass outright under
  // concurrent rendering, so a render-phase clearTimeout can cancel a timer for
  // a reseed no commit ever carried out. An effect's cleanup also runs on the
  // edge a render can never reach - the form going away - which is what keeps a
  // save's timer from outliving the form. It runs exactly once per owner change.
  // biome-ignore lint/correctness/useExhaustiveDependencies: owner is the trigger, not a read - the cleanup it gates clears a timer armed by the owner before it
  useEffect(() => () => clearTimeout(clearTimerRef.current), [owner]);

  function setStatus(next: SaveStatus): void {
    clearTimeout(clearTimerRef.current);
    setSaveStatus(next);
    if (next.kind === "saved") {
      clearTimerRef.current = setTimeout(() => {
        setSaveStatus((prev) => (prev === next ? null : prev));
      }, STATUS_CLEAR_MS);
    }
  }

  function updateSection<K extends keyof LaunchFormState>(
    key: K,
    wireField: string,
    value: LaunchFormState[K] extends Record<string, infer V> ? V : never,
  ): void {
    setState((s) => ({ ...s, [key]: { ...s[key], [wireField]: value } }));
  }
  const updateScalar = (wireField: string, value: string) => updateSection("scalars", wireField, value);
  const updateList = (wireField: string, values: string[]) => updateSection("lists", wireField, values);
  const updateExplicitEmpty = (wireField: string, checked: boolean) =>
    updateSection("explicitEmpty", wireField, checked);
  const updateEnvMap = (wireField: string, value: Record<string, string>) => updateSection("envMaps", wireField, value);
  const updateMcpList = (wireField: string, items: MCPServerSpec[]) => updateSection("mcpLists", wireField, items);

  // validateScalarPathFields mirrors assets/launchconfig.js's validate()
  // item (1): every path-kind scalar input not currently inactive due to
  // prompt-mode. A stored project path may be relative to the project, which
  // evener/path/validate cannot judge (it knows only absolute and home-relative
  // paths), so one the user has not changed is left out rather than blocking
  // the save of another field. pathList/mcpServerList entries are validated once, at
  // add-time, in their own field components instead of re-validated here -
  // a deliberate scope simplification from the legacy's own defensive
  // re-validation pass (see this task's own report).
  async function validateScalarPathFields(): Promise<boolean> {
    const modes = {
      systemPromptMode: state.scalars.systemPromptMode,
      systemPromptAppendMode: state.scalars.systemPromptAppendMode,
    };
    const errors: Record<string, string> = {};
    for (const opt of supportedOptions) {
      if (opt.kind !== "path" || !opt.pathKind) continue;
      if (inactivePromptDependent(opt.wireField, modes)) continue;
      const raw = (state.scalars[opt.wireField] ?? "").trim();
      if (!raw) continue;
      const unchanged = raw === seed.baseline.scalars[opt.wireField]?.trim();
      if (layer === "project" && unchanged && !/^(\/|~(\/|$))/.test(raw)) continue;
      const result = await validatePath(raw, schemaPathKind(opt.pathKind));
      if (!result.valid) errors[opt.wireField] = result.error || "invalid path";
    }
    setFieldErrors(errors);
    return Object.keys(errors).length === 0;
  }

  async function handleSubmit(): Promise<void> {
    if (busy) return;
    const valid = await validateScalarPathFields();
    if (!valid) return; // matches the legacy's own "returns early, no save attempted" - no status-line change
    setBusy(true);
    try {
      const resolved = await onSave(collectConfig(supportedOptions, state));
      if (drafts?.get(scope)?.state === state) drafts.delete(scope);
      setSeed((previous) => (previous.owner === owner ? { ...previous, baseline: state } : previous));
      setConflict(false);
      setStatus({ kind: "saved", text: formatSavedAt() });
      toast.push("success", successToast);
      onSaved?.(resolved);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      if (matchesEnvCredentialError(message) && supportedOptions.some((o) => o.wireField === "env")) {
        setFieldErrors((e) => ({ ...e, env: message }));
      }
      setStatus({ kind: "error", text: `Error: ${message}` });
      toast.push("error", "Save failed");
    } finally {
      setBusy(false);
    }
  }

  function renderOption(opt: LaunchOption) {
    if (isPromptCompositeWireField(opt.wireField)) {
      const spec = PROMPT_COMPOSITE_SPECS[opt.wireField];
      if (!spec) return null;
      return (
        <PromptCompositeField
          option={opt}
          layer={layer}
          modeValue={state.scalars[opt.wireField] ?? ""}
          fileValue={state.scalars[spec.fileWire] ?? ""}
          textValue={state.scalars[spec.textWire] ?? ""}
          onModeChange={(v) => updateScalar(opt.wireField, v)}
          onFileChange={(v) => updateScalar(spec.fileWire, v)}
          onTextChange={(v) => updateScalar(spec.textWire, v)}
          fileGlobalDefaultHint={globalDefaultHint(spec.fileWire, layer, globalDefaults)}
          textGlobalDefaultHint={globalDefaultHint(spec.textWire, layer, globalDefaults)}
          fileError={fieldErrors[spec.fileWire]}
          paths={paths}
        />
      );
    }

    if (isCollectionKind(opt.kind)) {
      const effective = resolvedValue(opt, resolvedDefaults);
      switch (opt.kind) {
        case "pathList":
          return (
            <PathListField
              option={opt}
              items={state.lists[opt.wireField] ?? []}
              onChange={(v) => updateList(opt.wireField, v)}
              validatePath={validatePath}
              paths={paths}
              inheritedItems={inheritedItems(effective, state.lists[opt.wireField] ?? [], (s) => s, asStringList)}
            />
          );
        case "modelList":
          return (
            <ModelListField
              option={opt}
              host={host}
              items={state.lists[opt.wireField] ?? []}
              onChange={(v) => updateList(opt.wireField, v)}
              explicitEmpty={state.explicitEmpty[opt.wireField] ?? false}
              onExplicitEmptyChange={(checked) => updateExplicitEmpty(opt.wireField, checked)}
              inheritedItems={inheritedItems(effective, state.lists[opt.wireField] ?? [], (s) => s, asStringList)}
            />
          );
        case "envMap": {
          const localEnv = state.envMaps[opt.wireField] ?? {};
          const localEntries = Object.entries(localEnv).map(([name, value]) => ({ name, value }));
          return (
            <EnvMapField
              option={opt}
              value={localEnv}
              onChange={(v) => updateEnvMap(opt.wireField, v)}
              inheritedItems={inheritedItems(effective, localEntries, (e) => e.name, asEnvObjects)}
            />
          );
        }
        default: // mcpServerList
          return (
            <McpServerListField
              option={opt}
              items={state.mcpLists[opt.wireField] ?? []}
              onChange={(v) => updateMcpList(opt.wireField, v)}
              validateCommand={(command) => validatePath(command, "command")}
              inheritedItems={inheritedItems(effective, state.mcpLists[opt.wireField] ?? [], (s) => s.name, asMcpList)}
            />
          );
      }
    }

    return (
      <ScalarField
        option={opt}
        layer={layer}
        value={state.scalars[opt.wireField] ?? ""}
        onChange={(v) => updateScalar(opt.wireField, v)}
        globalDefaultHint={globalDefaultHint(opt.wireField, layer, globalDefaults)}
        error={fieldErrors[opt.wireField]}
        resolvedDefaults={resolvedDefaults}
        paths={paths}
        host={host}
      />
    );
  }

  const renderable = supportedOptions.filter((opt) => !PROMPT_DEPENDENT_WIRE_FIELDS.has(opt.wireField));
  const groups = groupOptions(renderable);

  return (
    // A plain div, not a <form>: every pathList/modelList/envMap/
    // mcpServerList field renders its own CollectionEditor, which is
    // itself a <form> (so Enter-to-add works on its own add-row) - nesting
    // this component's Save action inside a SECOND, outer <form> is invalid
    // HTML (a real bug this task's own tests caught via React's dev-mode
    // warning) and risks a stray Enter keypress in one collection's add
    // field bubbling into a submit of the whole page. Save is therefore a
    // plain button click, not a form submission.
    //
    // Unremarked side effect of that fix, worth being explicit about: since
    // this root is no longer a <form> at all, pressing Enter in a plain
    // scalar text/integer field (Agent, Base URL, a system-prompt path, ...)
    // no longer submits the whole page the way a native <form> would - the
    // legacy engine got that for free from the browser; this port doesn't
    // reintroduce it. The Save button remains reachable by keyboard
    // (Tab-then-Enter/Space on the button itself) - only the "Enter from
    // any field submits" shortcut is gone.
    <div className={CLASS.root}>
      {groups.map((group, index) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: group.group repeats when the legacy header-per-change rule re-opens the same name non-contiguously (see groupOptions) - the segment's position is the only stable identity.
        <div key={`${group.group}-${index}`} className={CLASS.group}>
          <div className={CLASS.groupHeader} data-launch-group="">
            <Eyebrow>
              {group.group === "Agent"
                ? "Agent behavior"
                : group.group === "Model"
                  ? "Model and reasoning"
                  : group.group}
            </Eyebrow>
          </div>
          {group.options.map((opt) => (
            <div key={opt.field} className={CLASS.field}>
              {renderOption(opt)}
            </div>
          ))}
        </div>
      ))}
      {conflict && (
        <InlineNotice
          data-reason="host-changed"
          action={
            <Button type="button" onClick={() => adoptHostValues()}>
              Use the host's values
            </Button>
          }
        >
          These settings changed on the host while you were editing. Saving will overwrite the newer values.
        </InlineNotice>
      )}
      <div className={CLASS.actions} data-dirty={dirty || undefined}>
        <Button type="button" data-testid="save-defaults" onClick={() => void handleSubmit()} disabled={busy}>
          {layer === "project" ? "Save project overrides" : "Save session defaults"}
        </Button>
        {dirty && (
          <Button variant="quiet" type="button" disabled={busy} onClick={adoptHostValues}>
            Discard
          </Button>
        )}
        <div className={CLASS.status} aria-live="polite" data-testid="launch-config-status" data-state={status?.kind}>
          {status?.kind === "error" ? (
            <InlineNotice tone="danger" live="off">
              {status.text}
            </InlineNotice>
          ) : dirty ? (
            `Unsaved · ${host ?? "local"}`
          ) : (
            status?.text
          )}
        </div>
      </div>
    </div>
  );
}
