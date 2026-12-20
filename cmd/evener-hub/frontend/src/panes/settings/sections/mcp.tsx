// mcp.tsx is the "MCP servers" settings section: a host-scoped "Discovered
// servers" block (evener/mcp/overview, with OAuth sign-in and sign-out
// controls) above two editable lists on the selected host's global launch
// layer - "MCP config files" (mcpConfigs: string[], reusing
// dirListSetting.tsx's PathListEditor) and "Inline MCP servers" (mcps:
// MCPServerSpec[], a CollectionEditor taking "name command [args...]" entries,
// the same syntax the launch-config form's McpServerListField uses, with no
// picker assistance, matching the legacy).
//
// Config files browse as kind="file", so the picker lists the JSON files
// themselves and clicking one fills the field - beyond parity, where the
// legacy gave the directory lists (plugins/skills) a picker and left config
// files typeahead-only, an asymmetry with no principled reason.

import type {
  MCPServerOAuthCompleteResponse,
  MCPServerOAuthLoginResponse,
  MCPServerSpec,
  SettingsMCPServerEntry,
  SettingsOverviewResponse,
} from "@evener/appwire-client";
import { friendlyErrorMessage, isEndpointConflict, LOCAL_HOST } from "@evener/appwire-client";
import { type FormEvent, type ReactNode, useLayoutEffect, useRef, useState } from "react";
import { openInNewTab } from "../../../shell/openInNewTab";
import { extensionsStoreForHost, useExtensionsStoreForHost } from "../../../stores/extensions";
import surfaceStyles from "../../../styles/surface.module.css";
import {
  Button,
  Chip,
  type CollectionAddResult,
  CollectionEditor,
  ConfirmDialog,
  Dialog,
  EmptyState,
  FormRow,
  InlineNotice,
  Input,
  ListRow,
  OpenButton,
  Skeleton,
  useToasts,
} from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { useEditorLifetime } from "./credentials/useEditorLifetime";
import { PathListEditor } from "./dirListSetting";
import { HostScopedSurface } from "./hostScopedSurface";
import {
  MCP_SERVER_ENTRY_USAGE,
  mcpServerKey,
  mcpServerLabel,
  parseMcpServerEntry,
} from "./launchShared/collectionFields";
import { launchFormPaths } from "./launchShared/fields";
import styles from "./mcp.module.css";
import {
  completeMCPOAuth,
  loginMCPOAuth,
  logoutMCPOAuth,
  type MCPLoginOptions,
  mcpLoginParams,
  useMCPOverview,
} from "./mcpOAuth";
import { SectionGate } from "./sectionGate";
import { useHostScopedLoad } from "./useConnectedEffect";

const CLASS = {
  page: requireClass(styles.page, "mcp.module.css", "page"),
  help: requireClass(styles.help, "mcp.module.css", "help"),
  section: requireClass(styles.section, "mcp.module.css", "section"),
  sectionHelp: requireClass(styles.sectionHelp, "mcp.module.css", "sectionHelp"),
  list: requireClass(styles.list, "mcp.module.css", "list"),
  serverName: requireClass(styles.serverName, "mcp.module.css", "serverName"),
  dialog: requireClass(styles.dialog, "mcp.module.css", "dialog"),
  dialogActions: requireClass(styles.dialogActions, "mcp.module.css", "dialogActions"),
};

const PANE_HEADING = `${surfaceStyles.settingsSectionHeading} ${surfaceStyles.settingsSectionHeadingPaneTitle}`;
const BODY_HEADING = `${surfaceStyles.settingsSectionHeading} ${surfaceStyles.settingsSectionHeadingBody}`;

/** The settings-overview hook shape the Settings route still passes in; the
 * section's discovered block now reads the selected host's evener/mcp/overview
 * itself. */
export interface SettingsOverviewLike {
  data: SettingsOverviewResponse | null;
  loading: boolean;
  error: string | null;
  /** Loads once: a no-op while `data` is already populated. */
  fetch(): Promise<void>;
  /** Always re-requests, joining an in-flight request when there is one. */
  refresh(): Promise<void>;
}

export interface McpSectionProps {
  /** Accepted for the Settings route's wired section; the discovered block
   *  now reads the selected host's evener/mcp/overview directly. */
  useOverviewStore?: () => SettingsOverviewLike;
  /** The host whose own global launch layer this section edits (component
   * 07b). Defaults to the local hub, so a direct render is today's local
   * section. */
  host?: string;
}

interface OAuthPromptBase {
  row: SettingsMCPServerEntry;
  login: MCPLoginOptions;
}

type OAuthPrompt =
  | ({ kind: "client-required"; continuation?: string } & OAuthPromptBase)
  | ({ kind: "redirect"; flowId: string; authUrl: string } & OAuthPromptBase);

interface ActionNotice {
  tone: "neutral" | "danger";
  reason: string;
  text: string;
}

export function McpSection({ host = LOCAL_HOST }: McpSectionProps) {
  // The extensions instance for the selected host: the controller's own store
  // for the local hub, a per-host instance (over evener/host/request) for a
  // remote one, so the global launch layer this section edits - and the path
  // helpers it validates an entry with - are that host's own. Same seam as
  // dirListSetting.tsx, which edits two other fields of this same layer.
  const store = extensionsStoreForHost(host);
  const overview = useMCPOverview(host);
  const layer = useExtensionsStoreForHost(host, (s) => s.launchLayer);
  const launchLayerError = useExtensionsStoreForHost(host, (s) => s.launchLayerError);
  const toasts = useToasts();

  const [pendingRemoveServerIndex, setPendingRemoveServerIndex] = useState<number | null>(null);
  const [removeServerBusy, setRemoveServerBusy] = useState(false);
  const [oauthPrompt, setOAuthPrompt] = useState<OAuthPrompt | null>(null);
  const [actionNotice, setActionNotice] = useState<ActionNotice | null>(null);
  const [mutationInFlight, setMutationInFlight] = useState(false);

  const alive = useEditorLifetime();
  const hostRef = useRef(host);
  const previousHost = useRef(host);
  const operationCounter = useRef(0);
  const activeMutation = useRef<number | null>(null);
  const mutationInFlightRef = useRef(false);

  useLayoutEffect(() => {
    hostRef.current = host;
    if (previousHost.current === host) return;
    previousHost.current = host;
    operationCounter.current += 1;
    activeMutation.current = null;
    mutationInFlightRef.current = false;
    setMutationInFlight(false);
    setOAuthPrompt(null);
    setActionNotice(null);
  }, [host]);

  // useHostScopedLoad, not a bare mount-once effect: a direct deep link to
  // /settings/mcp can mount this section before AppShell's connect() handshake
  // finishes, and it re-runs when the selected host changes - and when it comes
  // BACK after being away - so this section shows THAT host's layer rather than
  // leaving this one's on screen (or its own failure standing).
  useHostScopedLoad(host, () => store.getState().fetchLaunchLayer(), [store]);

  // A successful MCP edit changes the set a spawned session discovers, so the
  // selected host's overview re-probes immediately rather than waiting for the
  // debounced launch-config notification echo.
  function refreshDiscoveredAfterEdit() {
    void overview.refresh();
  }

  // The layer on screen may be stale after a failed refresh, and stays stale
  // until a recovery refresh actually lands (fetchLaunchLayer clears the error
  // the moment it starts). The editors stay mounted so typing survives, but
  // nothing saves unless a layer is loaded, the last read succeeded, and no
  // read is in flight: a write from a stale snapshot could overwrite edits
  // made to the file elsewhere. Returns the layer to write from, or null.
  function writableLayer() {
    const { launchLayer, launchLayerError, launchLayerLoading } = store.getState();
    return launchLayer !== null && launchLayerError === null && !launchLayerLoading ? launchLayer : null;
  }

  function refusal(): string {
    const { launchLayerError } = store.getState();
    return launchLayerError !== null
      ? `Can't save while the launch settings fail to load: ${launchLayerError}`
      : "Can't save while the launch settings are loading. Try again in a moment.";
  }

  async function handleAddConfig(path: string): Promise<CollectionAddResult> {
    const validated = await store.getState().validatePath(path, "file");
    if (!validated.valid) return { ok: false, error: validated.error || "path does not exist" };
    const current = writableLayer();
    if (current === null) return { ok: false, error: refusal() };
    const canonical = validated.path || path;
    const nextList = [...(current.mcpConfigs ?? []), canonical];
    try {
      await store.getState().setLaunchLayer({ ...current, mcpConfigs: nextList });
      refreshDiscoveredAfterEdit();
      return { ok: true };
    } catch (err) {
      return { ok: false, error: friendlyErrorMessage(err) };
    }
  }

  async function handleRemoveConfig(path: string): Promise<void> {
    const current = writableLayer();
    if (current === null) {
      toasts.push("error", refusal());
      return;
    }
    const nextList = (current.mcpConfigs ?? []).filter((p) => p !== path);
    try {
      await store.getState().setLaunchLayer({ ...current, mcpConfigs: nextList });
      refreshDiscoveredAfterEdit();
    } catch (err) {
      toasts.push("error", `Remove failed: ${friendlyErrorMessage(err)}`);
    }
  }

  async function handleAddServer(value: string): Promise<CollectionAddResult> {
    const entry = parseMcpServerEntry(value);
    if (entry === null) return { ok: false, error: MCP_SERVER_ENTRY_USAGE };
    try {
      const validated = await store.getState().validatePath(entry.command, "command");
      if (!validated.valid) return { ok: false, error: validated.error || "command not found" };
      const current = writableLayer();
      if (current === null) return { ok: false, error: refusal() };
      const nextList = [...(current.mcps ?? []), entry];
      await store.getState().setLaunchLayer({ ...current, mcps: nextList });
      refreshDiscoveredAfterEdit();
      return { ok: true };
    } catch (err) {
      return { ok: false, error: friendlyErrorMessage(err) };
    }
  }

  async function handleConfirmRemoveServer() {
    const index = pendingRemoveServerIndex;
    if (index === null) return;
    setRemoveServerBusy(true);
    try {
      const current = writableLayer();
      if (current === null) throw new Error(refusal());
      const nextList = (current.mcps ?? []).filter((_, i) => i !== index);
      await store.getState().setLaunchLayer({ ...current, mcps: nextList });
      refreshDiscoveredAfterEdit();
    } catch (err) {
      toasts.push("error", `Remove failed: ${friendlyErrorMessage(err)}`);
    } finally {
      setRemoveServerBusy(false);
      setPendingRemoveServerIndex(null);
    }
  }

  function showActionError(reason: string, message: string): void {
    setActionNotice({ tone: "danger", reason, text: message });
    toasts.push("error", message, reason);
  }

  function showActionWarning(reason: string, message: string): void {
    setActionNotice({ tone: "neutral", reason, text: message });
    toasts.push("warning", message, reason);
  }

  function isCurrentOperation(op: number, operationHost: string): boolean {
    return alive.current && operationCounter.current === op && hostRef.current === operationHost;
  }

  function beginOperation(): number | null {
    if (mutationInFlightRef.current) return null;
    const op = ++operationCounter.current;
    activeMutation.current = op;
    mutationInFlightRef.current = true;
    setMutationInFlight(true);
    return op;
  }

  function finishOperation(op: number): void {
    if (activeMutation.current !== op) return;
    activeMutation.current = null;
    mutationInFlightRef.current = false;
    if (alive.current) setMutationInFlight(false);
  }

  function closeOAuthPrompt(): void {
    // Closing the prompt invalidates any in-flight request: a late response
    // must not open a tab, reopen the prompt, or report against a fresh list.
    operationCounter.current += 1;
    activeMutation.current = null;
    mutationInFlightRef.current = false;
    if (alive.current) setMutationInFlight(false);
    setOAuthPrompt(null);
  }

  function applyLoginResponse(
    row: SettingsMCPServerEntry,
    login: MCPLoginOptions,
    response: MCPServerOAuthLoginResponse,
  ): void {
    setActionNotice(null);
    if (response.clientRequired) {
      setOAuthPrompt({
        kind: "client-required",
        row,
        login,
        continuation: response.continuation,
      });
      return;
    }
    if (response.authUrl === undefined || response.authUrl === "" || response.flowId === undefined) {
      throw new Error("MCP sign-in did not return an authorization URL");
    }
    openInNewTab(response.authUrl);
    setOAuthPrompt({
      kind: "redirect",
      row,
      login,
      flowId: response.flowId,
      authUrl: response.authUrl,
    });
  }

  async function startLogin(row: SettingsMCPServerEntry, login: MCPLoginOptions = {}): Promise<void> {
    const op = beginOperation();
    if (op === null) return;
    const operationHost = host;
    setActionNotice(null);
    try {
      const response = await loginMCPOAuth(operationHost, mcpLoginParams(row, login));
      if (!isCurrentOperation(op, operationHost)) return;
      applyLoginResponse(row, login, response);
    } catch (err) {
      if (!isCurrentOperation(op, operationHost)) return;
      const stale = isEndpointConflict(err);
      showActionError(stale ? "mcp-oauth-stale-endpoint" : "mcp-oauth-login-failed", friendlyErrorMessage(err));
      if (stale) void overview.refresh();
    } finally {
      finishOperation(op);
    }
  }

  async function handleClientSubmit(clientId: string, clientSecret: string): Promise<void> {
    const prompt = oauthPrompt;
    if (prompt?.kind !== "client-required") return;
    const op = beginOperation();
    if (op === null) return;
    const operationHost = host;
    setActionNotice(null);
    const login: MCPLoginOptions = {
      ...prompt.login,
      clientId,
      ...(clientSecret !== "" ? { clientSecret } : {}),
      ...(prompt.continuation !== undefined ? { continuation: prompt.continuation } : {}),
    };
    try {
      const response = await loginMCPOAuth(operationHost, mcpLoginParams(prompt.row, login));
      if (!isCurrentOperation(op, operationHost)) return;
      applyLoginResponse(prompt.row, prompt.login, response);
    } catch (err) {
      if (!isCurrentOperation(op, operationHost)) return;
      const stale = isEndpointConflict(err);
      showActionError(stale ? "mcp-oauth-stale-endpoint" : "mcp-oauth-login-failed", friendlyErrorMessage(err));
      if (stale) {
        closeOAuthPrompt();
        void overview.refresh();
        return;
      }
      throw err;
    } finally {
      finishOperation(op);
    }
  }

  async function handleCompleteSubmit(redirectUrl: string): Promise<void> {
    const prompt = oauthPrompt;
    if (prompt?.kind !== "redirect") return;
    const op = beginOperation();
    if (op === null) return;
    const operationHost = host;
    setActionNotice(null);
    try {
      let response: MCPServerOAuthCompleteResponse;
      try {
        response = await completeMCPOAuth(operationHost, {
          name: prompt.row.name,
          flowId: prompt.flowId,
          redirectUrl,
        });
      } catch (err) {
        if (!isCurrentOperation(op, operationHost)) return;
        const stale = isEndpointConflict(err);
        showActionError(stale ? "mcp-oauth-stale-endpoint" : "mcp-oauth-complete-failed", friendlyErrorMessage(err));
        if (stale) {
          closeOAuthPrompt();
          void overview.refresh();
          return;
        }
        throw err;
      }
      if (!isCurrentOperation(op, operationHost)) return;
      if (response.clientRequired) {
        setOAuthPrompt({
          kind: "client-required",
          row: prompt.row,
          login: prompt.login,
          continuation: response.continuation,
        });
        return;
      }
      if (response.restart) {
        const freshRow: SettingsMCPServerEntry = {
          ...prompt.row,
          endpointFingerprint: undefined,
          logoutEndpointFingerprint: undefined,
        };
        const freshLogin: MCPLoginOptions =
          prompt.login.scopes !== undefined && prompt.login.scopes.length > 0 ? { scopes: prompt.login.scopes } : {};
        try {
          const loginResponse = await loginMCPOAuth(operationHost, mcpLoginParams(freshRow, freshLogin));
          if (!isCurrentOperation(op, operationHost)) return;
          applyLoginResponse(freshRow, freshLogin, loginResponse);
          void overview.refresh();
        } catch (err) {
          if (!isCurrentOperation(op, operationHost)) return;
          const stale = isEndpointConflict(err);
          showActionError(stale ? "mcp-oauth-stale-endpoint" : "mcp-oauth-login-failed", friendlyErrorMessage(err));
          closeOAuthPrompt();
          void overview.refresh();
        }
        return;
      }
      setActionNotice(null);
      setOAuthPrompt(null);
    } finally {
      finishOperation(op);
    }
  }

  async function handleSignOut(row: SettingsMCPServerEntry): Promise<void> {
    const op = beginOperation();
    if (op === null) return;
    const operationHost = host;
    setActionNotice(null);
    try {
      const response = await logoutMCPOAuth(operationHost, {
        name: row.name,
        ...(row.logoutEndpointFingerprint !== undefined
          ? { expectedEndpointFingerprint: row.logoutEndpointFingerprint }
          : {}),
      });
      if (!isCurrentOperation(op, operationHost)) return;
      if (response.warning !== undefined && response.warning !== "") {
        showActionWarning("mcp-oauth-revocation-warning", response.warning);
      }
      await overview.refresh();
    } catch (err) {
      if (!isCurrentOperation(op, operationHost)) return;
      const stale = isEndpointConflict(err);
      showActionError(stale ? "mcp-oauth-stale-endpoint" : "mcp-oauth-logout-failed", friendlyErrorMessage(err));
      if (stale) await overview.refresh();
    } finally {
      finishOperation(op);
    }
  }

  function handleGrantScopes(row: SettingsMCPServerEntry): void {
    void startLogin(row, { scopes: row.requiredScopes ?? [], issuer: row.issuer });
  }

  const oauthActionsDisabled = mutationInFlight || oauthPrompt !== null;

  function rowAction(row: SettingsMCPServerEntry): ReactNode {
    if (!row.oauthEligible) return undefined;
    if (row.oauthNeedsReset) {
      if (row.logoutEndpointFingerprint === undefined || row.logoutEndpointFingerprint === "") {
        return undefined;
      }
      return (
        <Button
          size="sm"
          variant="quiet"
          data-action="clear-oauth"
          aria-label={`Clear OAuth credentials ${row.name}`}
          disabled={oauthActionsDisabled}
          onClick={() => void handleSignOut(row)}
        >
          Clear credentials
        </Button>
      );
    }
    if (row.oauthState === "signed_in" || row.oauthState === "refreshing") {
      return (
        <Button
          size="sm"
          variant="quiet"
          data-action="sign-out"
          aria-label={`Sign out ${row.name}`}
          disabled={oauthActionsDisabled}
          onClick={() => void handleSignOut(row)}
        >
          Sign out
        </Button>
      );
    }
    if (row.oauthState === "reauth_required") {
      return (
        <Button
          size="sm"
          data-action="reconnect"
          aria-label={`Reconnect ${row.name}`}
          disabled={oauthActionsDisabled}
          onClick={() => void startLogin(row)}
        >
          Reconnect
        </Button>
      );
    }
    if (
      row.oauthState !== "unsigned" &&
      row.oauthState !== "needs_auth" &&
      (row.endpointFingerprint === undefined || row.endpointFingerprint === "")
    ) {
      return undefined;
    }
    return (
      <Button
        size="sm"
        data-action="sign-in"
        aria-label={`Sign in ${row.name}`}
        disabled={oauthActionsDisabled}
        onClick={() => void startLogin(row)}
      >
        Sign in
      </Button>
    );
  }

  const mcps = layer?.mcps ?? [];
  const pendingServer = pendingRemoveServerIndex !== null ? mcps[pendingRemoveServerIndex] : undefined;
  const discovered = overview.data;
  const discoveredServers = discovered?.servers ?? [];

  return (
    <section className={CLASS.page}>
      <h2 className={PANE_HEADING}>MCP servers</h2>
      <p className={CLASS.help}>MCP servers evener spawns alongside each session. Stored in the global launch layer.</p>

      <section className={CLASS.section} data-section="mcp-discovered">
        <h3 className={BODY_HEADING}>Discovered servers</h3>
        <p className={CLASS.sectionHelp}>Reachability and sign-in state, as probed from the selected host.</p>
        {overview.error !== null && (
          <InlineNotice
            tone="danger"
            live="status"
            data-reason="mcp-overview-error"
            action={
              <Button size="sm" onClick={() => void overview.refresh()}>
                Retry
              </Button>
            }
          >
            {overview.error}
          </InlineNotice>
        )}
        {discovered?.error !== undefined && <InlineNotice tone="danger">{discovered.error}</InlineNotice>}
        {actionNotice !== null && (
          <InlineNotice tone={actionNotice.tone} data-reason={actionNotice.reason}>
            {actionNotice.text}
          </InlineNotice>
        )}
        {overview.loading && overview.data === null ? (
          <Skeleton />
        ) : discoveredServers.length === 0 &&
          (discovered?.error !== undefined ||
            overview.error !== null) ? // The diagnostic already says why nothing was discovered.
        null : (
          <ul aria-label="Discovered MCP servers" className={CLASS.list}>
            {discoveredServers.length === 0 ? (
              <li data-testid="mcp-discovered-empty">
                <EmptyState size="compact" title="No MCP servers yet" />
              </li>
            ) : (
              discoveredServers.map((s) => {
                const requiredScopes = s.requiredScopes ?? [];
                const grantedScopes = s.grantedScopes ?? [];
                const deniedScopeSets = (s.deniedScopeSets ?? []).filter((set) => set.length > 0);
                return (
                  <li
                    key={s.name}
                    data-mcp-server={s.name}
                    data-mcp-status={s.status ?? ""}
                    data-oauth-state={s.oauthState ?? ""}
                    data-oauth-eligible={s.oauthEligible ? "true" : "false"}
                  >
                    {/* The name is the label alone and wraps in full; the
                        transport is the meta. */}
                    <ListRow
                      label={<span className={CLASS.serverName}>{s.name}</span>}
                      chips={
                        <>
                          <Chip tone={s.status === "available" ? "alive" : "danger"}>{s.status}</Chip>
                          {grantedScopes.length > 0 && (
                            <Chip kind="mcp-granted-scopes" variant="quiet" mono>
                              {grantedScopes.join(" ")}
                            </Chip>
                          )}
                        </>
                      }
                      meta={s.transport}
                      action={rowAction(s)}
                    />
                    {/* A probe error wraps in full under its row: the row's meta
                        is one truncated line, and this read-only row has no
                        detail view to reveal the rest. */}
                    {s.error !== undefined && (
                      <InlineNotice tone="danger" live="off" data-reason="probe-failed">
                        {s.error}
                      </InlineNotice>
                    )}
                    {requiredScopes.length > 0 && (
                      <InlineNotice
                        tone="neutral"
                        live="off"
                        data-reason="mcp-oauth-required-scopes"
                        action={
                          s.oauthNeedsReset ? undefined : (
                            <Button
                              size="sm"
                              data-action="grant-scopes"
                              aria-label={`Grant scopes for ${s.name}`}
                              disabled={oauthActionsDisabled}
                              onClick={() => handleGrantScopes(s)}
                            >
                              Grant scopes
                            </Button>
                          )
                        }
                      >
                        {`Required scopes: ${requiredScopes.join(", ")}`}
                      </InlineNotice>
                    )}
                    {deniedScopeSets.length > 0 && (
                      <InlineNotice
                        tone="danger"
                        live="off"
                        data-reason="mcp-oauth-denied-scopes"
                        data-denied-scopes={deniedScopeSets.map((set) => set.join(" ")).join(",")}
                      >
                        {`Denied scopes: ${deniedScopeSets.map((set) => set.join(" ")).join(", ")}`}
                      </InlineNotice>
                    )}
                  </li>
                );
              })
            )}
          </ul>
        )}
      </section>

      {/* The editors need a loaded layer: adding to one that never loaded
          would save a layer holding only the new entry. Once loaded, a failed
          refresh keeps them mounted, so an entry the reader is typing survives
          the error and the recovery after it. */}
      {layer === null ? (
        <SectionGate loading={launchLayerError === null} error={launchLayerError} />
      ) : (
        <>
          {launchLayerError !== null && <InlineNotice tone="danger">{launchLayerError}</InlineNotice>}
          <section className={CLASS.section}>
            <h3 className={BODY_HEADING}>MCP config files</h3>
            <PathListEditor
              paths={launchFormPaths(store)}
              label="MCP config files"
              addLabel="New config file"
              kind="file"
              items={layer?.mcpConfigs ?? []}
              onAdd={handleAddConfig}
              onRemove={handleRemoveConfig}
              emptyMessage="No MCP config files. Add one below."
              removeConfirmTitle="Remove config file"
              removeConfirmBody={(path) => `Remove "${path}" from MCP config files?`}
              addPlaceholder="/absolute/path/to/mcp.json"
            />
          </section>

          <section className={CLASS.section}>
            <h3 className={BODY_HEADING}>Inline MCP servers</h3>
            {/* Removal is index-keyed (MCPServerSpec has no id of its own; the
                legacy spliced by index too), so the confirm resolves the row's
                own position rather than filtering every identical spec. */}
            <CollectionEditor<MCPServerSpec>
              label="Inline MCP servers"
              items={mcps}
              getKey={mcpServerKey}
              renderItem={mcpServerLabel}
              removeLabel={(server) => `Remove ${server.name}`}
              onRemove={(server) => setPendingRemoveServerIndex(mcps.indexOf(server))}
              emptyMessage="No inline MCP servers. Add one below."
              addPlaceholder="name command args..."
              onAdd={handleAddServer}
            />
          </section>
        </>
      )}

      <ConfirmDialog
        open={pendingRemoveServerIndex !== null}
        title="Remove MCP server"
        confirmLabel="Remove"
        busy={removeServerBusy}
        onConfirm={() => void handleConfirmRemoveServer()}
        onCancel={() => setPendingRemoveServerIndex(null)}
      >
        {pendingServer !== undefined ? `Remove "${pendingServer.name}"?` : ""}
      </ConfirmDialog>

      {oauthPrompt?.kind === "client-required" && (
        <ClientRequiredDialog
          key={`client:${oauthPrompt.row.name}:${oauthPrompt.continuation ?? ""}`}
          name={oauthPrompt.row.name}
          onSubmit={handleClientSubmit}
          onCancel={closeOAuthPrompt}
        />
      )}
      {oauthPrompt?.kind === "redirect" && (
        <RedirectDialog
          key={`redirect:${oauthPrompt.flowId}`}
          name={oauthPrompt.row.name}
          authUrl={oauthPrompt.authUrl}
          onSubmit={handleCompleteSubmit}
          onCancel={closeOAuthPrompt}
        />
      )}
    </section>
  );
}

function ClientRequiredDialog({
  name,
  onSubmit,
  onCancel,
}: {
  name: string;
  onSubmit: (clientId: string, clientSecret: string) => Promise<void>;
  onCancel: () => void;
}) {
  const [clientId, setClientId] = useState("");
  const [clientSecret, setClientSecret] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const submitting = useRef(false);

  async function handleSubmit(event: FormEvent<HTMLFormElement>): Promise<void> {
    event.preventDefault();
    if (submitting.current) return;
    const id = clientId.trim();
    const secret = clientSecret;
    // Clear the form before the request: a secret is submitted once and never
    // rendered back, including if the retry needs another round or fails.
    setClientId("");
    setClientSecret("");
    if (id === "") {
      setError("A client ID is required.");
      return;
    }
    submitting.current = true;
    setBusy(true);
    setError(null);
    try {
      await onSubmit(id, secret);
    } catch (err) {
      setError(friendlyErrorMessage(err));
    } finally {
      submitting.current = false;
      setBusy(false);
    }
  }

  return (
    <Dialog
      open
      onClose={() => {
        if (!busy) onCancel();
      }}
      title={`Register ${name}`}
    >
      <form className={CLASS.dialog} onSubmit={(event) => void handleSubmit(event)}>
        <p className={CLASS.sectionHelp}>
          The authorization server requires a client registration for this server. Enter the client details to continue
          sign-in.
        </p>
        <FormRow label="Client ID" htmlFor="mcp-oauth-client-id" error={error ?? undefined}>
          <Input
            id="mcp-oauth-client-id"
            value={clientId}
            onChange={(event) => setClientId(event.target.value)}
            disabled={busy}
            autoComplete="off"
          />
        </FormRow>
        <FormRow
          label="Client secret"
          htmlFor="mcp-oauth-client-secret"
          help="Optional — leave empty if the authorization server does not require a secret."
        >
          <Input
            id="mcp-oauth-client-secret"
            type="password"
            value={clientSecret}
            onChange={(event) => setClientSecret(event.target.value)}
            disabled={busy}
            autoComplete="off"
          />
        </FormRow>
        <div className={CLASS.dialogActions}>
          <Button type="submit" data-action="oauth-client-submit" disabled={busy}>
            Continue
          </Button>
          <Button type="button" variant="quiet" data-action="oauth-cancel" onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </form>
    </Dialog>
  );
}

function RedirectDialog({
  name,
  authUrl,
  onSubmit,
  onCancel,
}: {
  name: string;
  authUrl: string;
  onSubmit: (redirectUrl: string) => Promise<void>;
  onCancel: () => void;
}) {
  const [value, setValue] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const submitting = useRef(false);

  async function handleSubmit(event: FormEvent<HTMLFormElement>): Promise<void> {
    event.preventDefault();
    if (submitting.current) return;
    const trimmed = value.trim();
    if (trimmed === "") {
      onCancel();
      return;
    }
    submitting.current = true;
    setBusy(true);
    setError(null);
    try {
      await onSubmit(trimmed);
    } catch (err) {
      setError(friendlyErrorMessage(err));
    } finally {
      submitting.current = false;
      setBusy(false);
    }
  }

  return (
    <Dialog
      open
      onClose={() => {
        if (!busy) onCancel();
      }}
      title={`Sign in to ${name}`}
    >
      <form className={CLASS.dialog} onSubmit={(event) => void handleSubmit(event)}>
        <p className={CLASS.sectionHelp}>
          Authorize in the browser, then paste the full redirect URL back here.{" "}
          <OpenButton href={authUrl} word="Open authorize URL" />
        </p>
        <FormRow label="Redirect URL" htmlFor="mcp-oauth-redirect-url" error={error ?? undefined}>
          <Input
            id="mcp-oauth-redirect-url"
            value={value}
            onChange={(event) => setValue(event.target.value)}
            placeholder="https://…"
            disabled={busy}
            autoComplete="off"
          />
        </FormRow>
        <div className={CLASS.dialogActions}>
          <Button type="submit" data-action="oauth-complete" disabled={busy}>
            Finish
          </Button>
          <Button type="button" variant="quiet" data-action="oauth-cancel" onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </form>
    </Dialog>
  );
}

/** McpSectionHostScope is the MCP settings section scoped to the settings
 * route's selected host (component 07b): the one shared HostPicker plus
 * McpSection. Its two editable lists (mcpConfigs, mcps) are fields of the
 * GLOBAL launch layer, which the launch-evener, plugins-dirs and skills-dirs
 * sections already host-scope - so without this the same layer would be a
 * different host's depending on which pane the user opened. */
export function McpSectionHostScope({ useOverviewStore }: McpSectionProps) {
  return (
    <HostScopedSurface>{(host) => <McpSection useOverviewStore={useOverviewStore} host={host} />}</HostScopedSurface>
  );
}
