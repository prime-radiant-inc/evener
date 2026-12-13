import type { InstanceEntry } from "@evener/appwire-client";
import { hostRequest, isLocalHost, LOCAL_HOST } from "@evener/appwire-client";
import { useCallback, useEffect, useState } from "react";
import { useConnectionStore } from "../../stores/connection";
import { credentialsStore, retryHostRead, useCredentialsStore, useHostInstances } from "../../stores/credentials";

/** Credential configuration is read from the hub, never a browser first-run flag.
 * A failed lookup is unknown; it must not send a configured user through setup.
 *
 * The instance list is host-dependent (component 07b): the selected host's own
 * registry answers, read through evener/host/request for a remote host, so the
 * spawn form describes the machine it is about to launch on. The controller's
 * rows stay the package store's (stores/credentials.ts's own store); a remote
 * host's land in its partition, so neither load can move the other. */
export function useProviderSetup(host: string = LOCAL_HOST, enabled = true) {
  const { client, state: connection } = useConnectionStore();
  const localState = useCredentialsStore();
  // The local partition is passive; only a remote partition starts a read.
  const hostState = useHostInstances(enabled ? host : LOCAL_HOST);
  const targetIsLocal = isLocalHost(host);
  const { instances, availableProviders, loading, error, writesRefused } = targetIsLocal ? localState : hostState;
  const load = useCallback(() => {
    // The controller's own listing is the package store's read.
    return credentialsStore.getState().fetch();
  }, []);
  // The retry path carries the same host, never a silent fallback to the
  // controller's instances. A remote host's read is owned by useHostInstances,
  // so its retry asks the store for whatever that needs - the registry first
  // when the registry's own read is what failed.
  const retry = useCallback(() => {
    if (targetIsLocal) return credentialsStore.getState().fetch();
    retryHostRead(host);
    return Promise.resolve();
  }, [targetIsLocal, host]);
  const [checkedClient, setCheckedClient] = useState<typeof client>(null);
  const [keyless, setKeyless] = useState<{ instances: typeof instances; status: "ready" | "missing" | "error" } | null>(
    null,
  );

  useEffect(() => {
    let cancelled = false;
    setCheckedClient(null);
    if (enabled && client && connection === "ready") {
      // A remote host's listing is read by useHostInstances (the one place that
      // knows the registry revision); the controller's own listing is still read
      // here. `checkedClient` marks the same moment either way - the effect
      // registered by useHostInstances above has already started that read.
      const attempted = targetIsLocal ? load() : Promise.resolve();
      void attempted
        .finally(() => {
          if (!cancelled) setCheckedClient(client);
        })
        .catch(() => {});
    }
    return () => {
      cancelled = true;
    };
  }, [enabled, client, connection, load, targetIsLocal]);

  const configured = instances.some(
    (instance) =>
      !instance.hidden &&
      !instance.loadError &&
      (instance.credentialRequired
        ? instance.activeSource !== "none" && instance.activeSource !== ""
        : !instance.implicit),
  );
  const implicitKeyless = instances.some(
    (instance) => !instance.hidden && !instance.loadError && !instance.credentialRequired && instance.implicit,
  );
  // The registry includes an implicit Ollama instance even on a fresh install
  // without a local server. It is available only if it actually offers models.
  // Explicitly configured endpoints retain their configuration on network failure.
  useEffect(() => {
    let cancelled = false;
    setKeyless(null);
    if (
      enabled &&
      client &&
      connection === "ready" &&
      checkedClient === client &&
      !loading &&
      !error &&
      !configured &&
      implicitKeyless
    ) {
      void hostRequest(client, host, "model/list", { includeDisabled: true }).then(
        (response) => {
          if (cancelled) return;
          const available = (response.data ?? []).some((model) =>
            instances.some(
              (instance) => !instance.hidden && !instance.credentialRequired && instance.name === model.provider,
            ),
          );
          setKeyless({ instances, status: available ? "ready" : "missing" });
        },
        () => {
          if (!cancelled) setKeyless({ instances, status: "error" });
        },
      );
    }
    return () => {
      cancelled = true;
    };
  }, [enabled, client, connection, host, checkedClient, loading, error, configured, implicitKeyless, instances]);
  const listingReady = targetIsLocal
    ? localState.listingEstablished && !localState.listingFromPreviousConnection
    : hostState.read;
  const status = resolveProviderSetupStatus({
    connected: Boolean(client) && connection === "ready",
    listingSettled: listingReady || (checkedClient === client && !loading),
    hasError: Boolean(error) || writesRefused,
    configured,
    implicitKeyless,
    keyless,
    instances,
  });
  return {
    status,
    instances,
    availableProviders,
    retry,
    instancesPending: Boolean(client) && connection === "ready" && (loading || !listingReady),
  };
}

type ProviderSetupStatus = "loading" | "error" | "ready" | "missing";

function resolveProviderSetupStatus({
  connected,
  listingSettled,
  hasError,
  configured,
  implicitKeyless,
  keyless,
  instances,
}: {
  connected: boolean;
  listingSettled: boolean;
  hasError: boolean;
  configured: boolean;
  implicitKeyless: boolean;
  keyless: { instances: readonly InstanceEntry[]; status: "ready" | "missing" | "error" } | null;
  instances: readonly InstanceEntry[];
}): ProviderSetupStatus {
  if (!connected || !listingSettled) return "loading";
  if (hasError) return "error";
  if (configured) return "ready";
  if (implicitKeyless) return keyless?.instances === instances ? keyless.status : "loading";
  return "missing";
}
