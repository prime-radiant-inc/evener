import type {
  MCPServerOAuthCompleteParams,
  MCPServerOAuthCompleteResponse,
  MCPServerOAuthLoginParams,
  MCPServerOAuthLoginResponse,
  MCPServerOAuthLogoutParams,
  MCPServerOAuthLogoutResponse,
  SettingsMCPOverview,
  SettingsMCPServerEntry,
} from "@evener/appwire-client";
import { friendlyErrorMessage, hostRequest, isLocalHost } from "@evener/appwire-client";
import { useCallback, useEffect, useRef, useState } from "react";
import {
  connectedClientPort,
  onConnectionNotification,
  onConnectionReplacedOrRecovered,
} from "../../../stores/connection";
import { remoteHostStoreClient } from "../../../stores/hostStoreClient";
import { useHostScopedLoad, useLaunchConfigRefresh } from "./useConnectedEffect";

export interface MCPOverviewState {
  data: SettingsMCPOverview | null;
  loading: boolean;
  error: string | null;
  refresh(): Promise<void>;
}

export interface MCPLoginOptions {
  scopes?: string[];
  issuer?: string;
  continuation?: string;
  clientId?: string;
  clientSecret?: string;
}

const mcpOAuthClient = connectedClientPort("mcpOAuth");

/** Builds the login request for one overview row: the row's endpoint
 * fingerprint binds the mutation to the endpoint it was displayed for, and the
 * optional fields carry scope step-up, client registration, or a retry. */
export function mcpLoginParams(row: SettingsMCPServerEntry, options: MCPLoginOptions = {}): MCPServerOAuthLoginParams {
  const params: MCPServerOAuthLoginParams = { name: row.name };
  if (row.endpointFingerprint !== undefined) {
    params.expectedEndpointFingerprint = row.endpointFingerprint;
  }
  if (options.scopes !== undefined && options.scopes.length > 0) params.scopes = options.scopes;
  if (options.issuer !== undefined && options.issuer !== "") params.issuer = options.issuer;
  if (options.continuation !== undefined && options.continuation !== "") {
    params.continuation = options.continuation;
  }
  if (options.clientId !== undefined) params.clientId = options.clientId;
  if (options.clientSecret !== undefined && options.clientSecret !== "") {
    params.clientSecret = options.clientSecret;
  }
  return params;
}

export function loginMCPOAuth(host: string, params: MCPServerOAuthLoginParams): Promise<MCPServerOAuthLoginResponse> {
  return hostRequest(mcpOAuthClient.requireClient(), host, "mcpServer/oauth/login", params);
}

export function completeMCPOAuth(
  host: string,
  params: MCPServerOAuthCompleteParams,
): Promise<MCPServerOAuthCompleteResponse> {
  return hostRequest(mcpOAuthClient.requireClient(), host, "mcpServer/oauth/complete", params);
}

export function logoutMCPOAuth(
  host: string,
  params: MCPServerOAuthLogoutParams,
): Promise<MCPServerOAuthLogoutResponse> {
  return hostRequest(mcpOAuthClient.requireClient(), host, "mcpServer/oauth/logout", params);
}

/** Reads the selected host's evener/mcp/overview. The read is host-scoped, so
 * the mounted section follows the host's own overview as it changes: it
 * re-probes on launch-config updates and on the host's OAuth completion
 * notification. A refresh keeps the last good overview on screen until the new
 * one arrives or fails; a host switch drops the previous host's rows. */
export function useMCPOverview(host: string): MCPOverviewState {
  const [data, setData] = useState<SettingsMCPOverview | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const requestVersion = useRef(0);
  const activeRefresh = useRef<Promise<void> | null>(null);

  const load = useCallback(
    (blank: boolean, isCancelled: () => boolean): Promise<void> => {
      const request = ++requestVersion.current;
      if (blank) setData(null);
      setError(null);
      setLoading(true);
      const promise = (async () => {
        try {
          const overview = await hostRequest(mcpOAuthClient.requireClient(), host, "evener/mcp/overview", {});
          if (isCancelled() || request !== requestVersion.current) return;
          setData(overview);
          setError(null);
        } catch (err) {
          if (isCancelled() || request !== requestVersion.current) return;
          setError(friendlyErrorMessage(err));
        } finally {
          if (!isCancelled() && request === requestVersion.current) setLoading(false);
        }
      })();
      activeRefresh.current = promise;
      return promise;
    },
    [host],
  );

  const { reload } = useHostScopedLoad(host, load, [host]);

  const refresh = useCallback((): Promise<void> => {
    reload();
    return activeRefresh.current ?? Promise.resolve();
  }, [reload]);

  useLaunchConfigRefresh(host, refresh);

  useEffect(() => {
    if (isLocalHost(host)) {
      return onConnectionNotification((notification) => {
        if (notification.method === "mcpServer/oauthLogin/completed") void refresh();
      });
    }
    return remoteHostStoreClient(host).onNotification((notification) => {
      if (notification.method === "mcpServer/oauthLogin/completed") void refresh();
    });
  }, [host, refresh]);

  useEffect(() => {
    if (isLocalHost(host)) return;
    // The local hub's launch-config subscription already refreshes on a
    // replaced or recovered controller connection; a remote host's overview
    // needs the same recovery signal so a failed read while disconnected does
    // not stay stale after reconnect.
    return onConnectionReplacedOrRecovered(() => {
      void refresh();
    });
  }, [host, refresh]);

  return { data, loading, error, refresh };
}
