import type { ProviderDescriptor } from "@evener/appwire-client";
import { useCallback, useEffect, useId, useRef, useState } from "react";
import { ResponsiveModal } from "../../../../shell/ResponsiveModal";
import { useCredentialsStore } from "../../../../stores/credentials";
import { Button, Disclosure, InlineNotice, Input, ListRow, Skeleton } from "../../../../widgets";
import { useConnectedEffect } from "../useConnectedEffect";
import styles from "./ProviderConnection.module.css";
import {
  authCapabilities,
  POPULAR_PROVIDER_IDS,
  type ProviderConnectionProps,
  providerPresentation,
  resolvedAuthModes,
} from "./providerConnectionModel";
import { SelectedConnection } from "./SelectedConnection";

export type { ProviderConnectionProps };

function ProviderChoice({
  row,
  disabled,
  onSelect,
}: {
  row: ProviderDescriptor;
  disabled: boolean;
  onSelect(row: ProviderDescriptor): void;
}) {
  const descriptionId = useId();
  const label = providerPresentation(row)?.label ?? row.name ?? row.id;
  return (
    <ListRow
      label={label}
      meta={<span id={descriptionId}>{authCapabilities(row)}</span>}
      aria-label={label}
      aria-describedby={descriptionId}
      data-auth-modes={resolvedAuthModes(row).join(" ")}
      disabled={disabled}
      onSelect={() => onSelect(row)}
    />
  );
}

function ProviderChoices({
  rows,
  disabled,
  onSelect,
}: {
  rows: ProviderDescriptor[];
  disabled: boolean;
  onSelect(row: ProviderDescriptor): void;
}) {
  return (
    <ul aria-label="Providers" className={styles.providers}>
      {rows.map((row) => (
        <li key={row.id}>
          <ProviderChoice row={row} disabled={disabled} onSelect={onSelect} />
        </li>
      ))}
    </ul>
  );
}

export function ProviderConnection(props: ProviderConnectionProps) {
  const store = useCredentialsStore();
  const [selected, setSelected] = useState<ProviderDescriptor | null>(null);
  const selectProvider = useCallback((row: ProviderDescriptor) => setSelected(row), []);
  const clearSelection = useCallback(() => setSelected(null), []);
  const [showAll, setShowAll] = useState(false);
  const [existingAccessOpen, setExistingAccessOpen] = useState(false);
  const [search, setSearch] = useState("");
  const errorRef = useRef<HTMLDivElement>(null);
  useConnectedEffect(store.fetch, [store.fetch]);
  useEffect(() => {
    if (store.error) errorRef.current?.focus();
  }, [store.error]);
  const popular = store.availableProviders.filter((row) => POPULAR_PROVIDER_IDS.has(row.id));
  const matching = store.availableProviders.filter((row) =>
    `${row.id} ${row.name ?? ""} ${providerPresentation(row)?.label ?? ""}`
      .toLowerCase()
      .includes(search.trim().toLowerCase()),
  );
  const listingUnavailable = store.loading || !!store.error;
  if (selected)
    return <SelectedConnection key={selected.id} provider={selected} {...props} onChange={clearSelection} />;
  return (
    <ResponsiveModal open onClose={props.onClose} title="Connect a provider">
      <div className={styles.body}>
        {store.loading && <Skeleton />}
        {store.error && (
          <InlineNotice
            tone="danger"
            tabIndex={-1}
            ref={errorRef}
            action={
              <Button variant="secondary" onClick={() => void store.fetch().catch(() => {})}>
                Retry
              </Button>
            }
          >
            Providers could not be loaded.
          </InlineNotice>
        )}
        {!showAll && <ProviderChoices rows={popular} disabled={listingUnavailable} onSelect={selectProvider} />}
        <Disclosure
          open={showAll}
          onOpenChange={setShowAll}
          summary="Show all providers"
          data-testid="show-all-providers"
        >
          <div className={styles.catalogue}>
            <label className={styles.searchLabel} htmlFor="provider-search">
              Search providers
              <Input
                id="provider-search"
                type="search"
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                onKeyDown={(event) => {
                  if (event.key === "Escape" && search && !event.nativeEvent.isComposing) {
                    event.preventDefault();
                    setSearch("");
                  }
                }}
              />
            </label>
            {!listingUnavailable && matching.length === 0 ? (
              <p role="status">No matching providers</p>
            ) : (
              <ProviderChoices rows={matching} disabled={listingUnavailable} onSelect={selectProvider} />
            )}
          </div>
        </Disclosure>
        <Disclosure
          open={existingAccessOpen}
          onOpenChange={setExistingAccessOpen}
          summary="Already configured access on this host?"
        >
          <Button variant="quiet" onClick={props.onOpenSettings}>
            Manage existing connections
          </Button>
        </Disclosure>
        <Button variant="quiet" onClick={props.onClose}>
          Cancel
        </Button>
      </div>
    </ResponsiveModal>
  );
}
