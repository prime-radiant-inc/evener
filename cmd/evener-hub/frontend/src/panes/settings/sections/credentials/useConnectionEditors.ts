import type { InstanceEntry, ProviderDescriptor } from "@evener/appwire-client";
import { useState } from "react";
import { draftFor, varRows } from "./instanceEdit";
import {
  claimOf,
  type DestinationClaim,
  EMPTY_VAR_DRAFT,
  type SettingsDraft,
  settingsOf,
} from "./providerConnectionModel";

export function useConnectionEditors(
  initialName: string,
  row: InstanceEntry | undefined,
  effectiveProvider: ProviderDescriptor,
) {
  const [newName, setNewName] = useState(initialName);
  const [newBaseUrl, setNewBaseUrl] = useState("");
  const [credentialCleared, setCredentialCleared] = useState(false);
  // Template variables a provider's registry entry declares. They are authored
  // here, on the add card, so a create carries them onto the instance; a
  // literal endpoint alone would drop the metadata those variables drive.
  const [addVars, setAddVars] = useState<Record<string, string>>(() =>
    Object.fromEntries(Object.keys(effectiveProvider.vars ?? {}).map((key) => [key, ""])),
  );
  // The explicit endpoint supplies BASE_URL. Keep other registry variables
  // (such as an Azure resource) editable without prompting for two URLs.
  const addVarRows = varRows({ ...EMPTY_VAR_DRAFT, vars: addVars }, effectiveProvider).filter(
    ({ key }) => key !== "BASE_URL",
  );

  const [endpointDraft, setEndpointDraft] = useState("");
  // The sanitized value the endpoint editor was opened with. The listing strips
  // query parameters and userinfo, so saving the seed back unchanged would
  // delete configuration the editor never displayed.
  const [endpointSeed, setEndpointSeed] = useState("");
  const [endpointClaim, setEndpointClaim] = useState<DestinationClaim | undefined>(undefined);

  const [settingsOpen, setSettingsOpen] = useState(false);
  const [settingsDraft, setSettingsDraft] = useState<SettingsDraft>(() => settingsOf(row));
  const [settingsBaseline, setSettingsBaseline] = useState<SettingsDraft>(() => settingsOf(row));
  const [settingsVars, setSettingsVars] = useState<Record<string, string>>({});
  const [settingsVarsBaseline, setSettingsVarsBaseline] = useState<Record<string, string>>({});
  const [settingsClaim, setSettingsClaim] = useState<DestinationClaim | undefined>(undefined);
  const settingsVarRows = varRows({ ...EMPTY_VAR_DRAFT, vars: settingsVars }, effectiveProvider);

  function openEndpointEditor(target: InstanceEntry | undefined) {
    setEndpointSeed(target?.baseUrl ?? "");
    setEndpointDraft(target?.baseUrl ?? "");
    setEndpointClaim(claimOf(target));
  }

  function clearEndpoint() {
    setEndpointDraft("");
    setEndpointClaim(undefined);
  }

  /** anchorSettings makes row the settings editor's claim and baseline. The
   * draft is reseeded only when the disclosure opens, never when a reconciled
   * save keeps the user's current values. */
  function anchorSettings(targetRow: InstanceEntry | undefined, keepDraft = false) {
    const seedValues = targetRow ? draftFor(targetRow, effectiveProvider).vars : {};
    if (!keepDraft) {
      setSettingsDraft(settingsOf(targetRow));
      setSettingsVars(seedValues);
    }
    setSettingsVarsBaseline(seedValues);
    setSettingsBaseline(settingsOf(targetRow));
    setSettingsClaim(claimOf(targetRow));
  }

  /** closeSettings ends the settings disclosure's edit and drops its claim. */
  function closeSettings() {
    setSettingsOpen(false);
    setSettingsClaim(undefined);
  }

  return {
    newName,
    setNewName,
    newBaseUrl,
    setNewBaseUrl,
    credentialCleared,
    setCredentialCleared,
    addVars,
    setAddVars,
    addVarRows,
    endpointDraft,
    setEndpointDraft,
    endpointSeed,
    setEndpointSeed,
    endpointClaim,
    setEndpointClaim,
    openEndpointEditor,
    clearEndpoint,
    settingsOpen,
    setSettingsOpen,
    settingsDraft,
    setSettingsDraft,
    settingsBaseline,
    settingsVars,
    setSettingsVars,
    settingsVarsBaseline,
    settingsClaim,
    setSettingsClaim,
    settingsVarRows,
    anchorSettings,
    closeSettings,
  };
}
