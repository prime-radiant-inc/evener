// MarketplaceSheet: the marketplace's editor (the 2026-09-07 spec's §3 sheet,
// restored). Opens from a Plugins-segment group header's Manage control and IS
// the edit surface: Name and the source are prefilled form fields, Save in the
// footer lights up when either differs, and a changed source says it will
// re-fetch. The catalog is not here - the Plugins segment's folds own it - so
// the sheet is the editor, the meta table, and one compact action line:
// Refresh left, the dangerQuiet Remove right behind its ConfirmDialog. A wide
// right Sheet on desktop, a bottom Sheet on mobile.
//
// The draft compares against its pinned baseline, not the live entry.
// Untouched forms follow canonical changes. Edited forms retain their input
// and require an explicit choice when the canonical source changes.
// An authoritative removal closes the sheet, except during its own rename,
// where the page re-selects the new name and the sheet stays open.

import type { AppwireClientLike, MarketplaceEntry } from "@evener/appwire-client";
import { errorText, marketplaceSourcePin, marketplaceSourceTakesRef } from "@evener/appwire-client";
import { HUB_WRITE_BUSY, isHubWriteBusy, marketplaceRemovalOutcome } from "@evener/appwire-client/state/extensions";
import { useEffect, useId, useRef, useState } from "react";
import { useIsMobile } from "../../../../shell/useIsMobile";
import { connectionStore } from "../../../../stores/connection";
import {
  Button,
  ConfirmDialog,
  FormRow,
  formatAbsoluteTime,
  InlineNotice,
  Input,
  PropertyList,
  Sheet,
  useFocusRehome,
  useToasts,
} from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { writeFailureText } from "../../../plugins/writeFailure";
import { useExtensionsHostState, useExtensionsHostStore } from "./hostStore";
import {
  emptyMarketplaceDraft,
  type MarketplaceDraft,
  marketplaceAddParams,
  marketplaceDraftFor,
  marketplaceDraftIncomplete,
  marketplaceEditParams,
  marketplaceSourceTouched,
} from "./marketplaceEdit";
import { MarketplaceSourceFields } from "./marketplaceSourceFields";
import styles from "./marketplacesPlugins.module.css";

const CLASS = {
  sheetForm: requireClass(styles.sheetForm, "marketplacesPlugins.module.css", "sheetForm"),
  sheetDivider: requireClass(styles.sheetDivider, "marketplacesPlugins.module.css", "sheetDivider"),
  metaList: requireClass(styles.metaList, "marketplacesPlugins.module.css", "metaList"),
  rowActions: requireClass(styles.rowActions, "marketplacesPlugins.module.css", "rowActions"),
  actionEnd: requireClass(styles.actionEnd, "marketplacesPlugins.module.css", "actionEnd"),
};

function lastUpdatedText(seconds: number): string {
  return seconds > 0 ? formatAbsoluteTime(seconds * 1000, { format: "locale" }) : "never";
}

export interface MarketplaceSheetProps {
  /** The marketplace the page has selected; null when nothing is open. The
   * sheet stays mounted with no name so dismissal animates out, and a null
   * name is what resets the draft between opens. */
  marketplaceName: string | null;
  open: boolean;
  onClose: () => void;
  /** True while the page holds the add form open: the sheet's no-target
   * mode, where a fresh draft posts evener/marketplace/add. */
  adding?: boolean;
  /** After a successful rename: the page re-selects the new name so the
   * sheet stays open on the same marketplace. */
  onRenamed: (oldName: string, newName: string) => void;
  /** Applied removals survive sheet dismissal and failed reconciliation until
   * the owning connection publishes a fresh authoritative list. */
  appliedRemovalNames: ReadonlySet<string>;
  /** The client identity that owned this render's mutation. */
  connectionClient: AppwireClientLike | null;
  /** Records a completed registry removal for the owning connection only. */
  onAppliedRemoval: (name: string, owner: AppwireClientLike | null, publicationVersion: number) => void;
}

export function MarketplaceSheet({
  marketplaceName,
  open,
  adding = false,
  onClose,
  onRenamed,
  appliedRemovalNames,
  connectionClient,
  onAppliedRemoval,
}: MarketplaceSheetProps) {
  const store = useExtensionsHostStore();
  const marketplaces = useExtensionsHostState((s) => s.marketplaces);
  const readError = useExtensionsHostState((s) => s.marketplacesError);
  const reading = useExtensionsHostState((s) => s.marketplacesLoading);
  const hubWriteBusy = useExtensionsHostState((s) => s.hubWriteBusy);
  const isMobile = useIsMobile();
  const toasts = useToasts();
  const ids = useId();
  const formId = `${ids}-form`;
  // Any commit that disables the body's focused control - Save going busy
  // mid-flight - keeps the keyboard in the sheet instead of dropping it to
  // <body>.
  const focusRoot = useRef<HTMLDivElement>(null);
  useFocusRehome(focusRoot);

  const entry =
    marketplaceName === null || marketplaces === null
      ? undefined
      : marketplaces.find((m) => m.name === marketplaceName);
  const sourcePin = entry === undefined ? "" : marketplaceSourcePin(entry.source);

  const [draft, setDraft] = useState<MarketplaceDraft | null>(null);
  const [baseline, setBaseline] = useState<MarketplaceEntry | null>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [pendingRemove, setPendingRemove] = useState(false);
  // The add form's branch-or-tag field: an edit cannot change a pin, so this
  // belongs to the add mode alone.
  const [refValue, setRefValue] = useState("");
  // Set for the span of a rename request: the old name vanishes from the
  // store when the response lands, and that vanish must not close the sheet.
  const pendingRename = useRef<string | null>(null);
  // The name the page has selected RIGHT NOW, readable from an async
  // continuation - an edit re-clones the repo, so seconds pass in which the
  // user can dismiss the sheet or open another marketplace.
  const liveName = useRef(marketplaceName);
  // The draft the sheet is showing RIGHT NOW, readable from the same
  // continuations: a late add result may only close or inline-error the draft
  // that submitted it, not an editor the page has moved on to.
  const liveDraft = useRef<MarketplaceDraft | null>(draft);
  // The host's extensions store the page has selected RIGHT NOW, readable from
  // the same continuations: a host switch or a replacement registration swaps
  // it while a save is in flight.
  const liveStore = useRef(store);
  // Synced in an effect, not during render: a render can be thrown away or
  // replayed under concurrent rendering, so a ref written there can end up
  // holding a value that was never committed. Only the async continuations
  // read them, and they run long after this commit.
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  useEffect(() => {
    liveName.current = marketplaceName;
    liveStore.current = store;
    liveDraft.current = draft;
  }, [marketplaceName, store, draft]);

  function seed(current: MarketplaceEntry): void {
    setBaseline(current);
    setDraft(marketplaceDraftFor(current));
    setFormError(null);
  }

  // A Remove confirmation is about the marketplace it was opened for - it
  // names that one and its Confirm removes it - so it goes with the draft
  // rather than retargeting itself at whatever the page selects next. A null
  // name (nothing open) clears the editor with it.
  const isAdd = entry === undefined && adding;
  // The form's own name is the add sheet's title or the entry's name it
  // edits: entry is defined on every non-add path that renders the form.
  const formAriaLabel = isAdd ? "Add marketplace" : entry !== undefined ? `Edit ${entry.name}` : "";
  // biome-ignore lint/correctness/useExhaustiveDependencies: identity changes reset the editor, same-name refreshes reconcile separately below - and toggling into add mode re-arms the fresh draft, so one add-after-add never inherits the last one's fields
  useEffect(() => {
    setPendingRemove(false);
    if (entry === undefined) {
      setBaseline(null);
      if (isAdd) {
        setDraft(emptyMarketplaceDraft());
        setRefValue("");
        setFormError(null);
      } else {
        setDraft(null);
        setFormError(null);
      }
      return;
    }
    seed(entry);
  }, [entry?.name, store, connectionClient, isAdd]);

  // The re-fetch warning tracks the source the form SHOWS, not the request: it
  // belongs on screen from the moment a kind is picked, which is before that
  // kind's field has a value and so before the model reports a source change
  // at all. A source nobody touched promises nothing, even when its field sits
  // empty because the entry had no URL to seed it with.
  const sourceTouched = baseline !== null && draft !== null && marketplaceSourceTouched(baseline, draft);
  // Empty/incomplete input is still a draft, even when it cannot produce a
  // valid edit request. It must not be silently reseeded by a refresh.
  const dirty = baseline !== null && draft !== null && (draft.name.trim() !== baseline.name.trim() || sourceTouched);
  const canonicalChanged =
    baseline !== null &&
    entry !== undefined &&
    (["kind", "url", "repo", "path", "ref", "sha"] as const).some((key) => baseline.source[key] !== entry.source[key]);
  const conflict = dirty && canonicalChanged;

  useEffect(() => {
    if (!dirty && entry !== undefined && baseline !== entry) {
      setBaseline(entry);
      setDraft(marketplaceDraftFor(entry));
    }
  }, [entry, baseline, dirty]);

  // The rename is over once the page has re-selected under the new name, the
  // host's store has swapped, or the connection was replaced - none of those
  // still owns the suppression - so this effect exists precisely to fire on
  // any of the three changing, which the dependency rule reads as extra
  // dependencies, because clearing a ref is all the body does. It must clear
  // BEFORE the close-on-vanish effect reads the ref in the same commit: a
  // rename the page has already re-selected, onto a name a concurrent remove
  // took back out of the list, is a vanished entry that has to close.
  // biome-ignore lint/correctness/useExhaustiveDependencies: `marketplaceName`, `store`, and `connectionClient` changing are the whole trigger, not extra dependencies
  useEffect(() => {
    pendingRename.current = null;
  }, [marketplaceName, store, connectionClient]);
  useEffect(() => {
    if (
      open &&
      marketplaceName !== null &&
      marketplaces !== null &&
      readError === null &&
      entry === undefined &&
      pendingRename.current === null
    )
      onClose();
  }, [open, marketplaceName, marketplaces, entry, readError, onClose]);

  const params = baseline !== null && draft !== null ? marketplaceEditParams(baseline, draft) : null;
  // The add form carries no baseline: its own completeness is the only gate.
  const canAdd = draft !== null && !marketplaceDraftIncomplete(draft);
  // A half-picked source is the one thing that blocks an otherwise valid save:
  // it would go out as a rename alone while the picker on screen says the
  // source moved too.
  const incomplete = draft !== null && marketplaceDraftIncomplete(draft);
  // The sheet's three mutations all name the marketplace as the sheet found
  // it, so only one may be in flight: a second sent while the first is
  // changing that name refreshes a marketplace that no longer answers to it.
  // The stores serialize every write behind this host's one hub write gate,
  // so any write in flight is what disables this sheet.
  const busy = hubWriteBusy || readError !== null;
  const removeDisabled = busy || (entry !== undefined && appliedRemovalNames.has(entry.name));
  const canSave = params !== null && !conflict && !busy && !reading && !(sourceTouched && incomplete);

  function update(patch: Partial<MarketplaceDraft>): void {
    setDraft((current) => (current === null ? current : { ...current, ...patch }));
  }

  async function handleAdd(): Promise<void> {
    if (!isAdd || draft === null || !canAdd) return;
    const addStore = store;
    const addClient = connectionClient;
    const submittedDraft = draft;
    setFormError(null);
    const stillOwnsAddDraft = (): boolean =>
      alive.current &&
      liveDraft.current === submittedDraft &&
      liveStore.current === addStore &&
      connectionStore.getState().client === addClient;
    try {
      await addStore.getState().addMarketplace(marketplaceAddParams(draft, refValue));
      // Reported wherever the user has navigated to: the write landed, and
      // the sheet closing is no reason to leave it unreported.
      toasts.push("success", `Added marketplace${draft.name.trim() ? ` ${draft.name.trim()}` : ""}`);
      if (stillOwnsAddDraft()) onClose();
    } catch (err) {
      const wasBusyRefused = isHubWriteBusy(err);
      const message = wasBusyRefused ? HUB_WRITE_BUSY : errorText(err);
      // Inline only while the sheet still shows the form that caused it; the
      // toast carries the failure either way.
      if (stillOwnsAddDraft()) setFormError(message);
      toasts.push("error", wasBusyRefused ? HUB_WRITE_BUSY : `Add marketplace failed: ${message}`);
    }
  }

  async function handleSave(): Promise<void> {
    if (entry === undefined || params === null || !canSave) return;
    setFormError(null);
    // The continuation belongs to the mounted sheet that issued the save: a
    // host switch remounts the whole host-scoped subtree, and a continuation
    // from the unmounted instance must not re-select, reseed, or error onto
    // the sheet that replaced it - same for a replacement connection's
    // rebuilt store. The toast still reports wherever the user has navigated.
    const saveStore = store;
    const saveClient = connectionClient;
    const stillOwnsSheet = (): boolean =>
      alive.current &&
      liveName.current === entry.name &&
      liveStore.current === saveStore &&
      connectionStore.getState().client === saveClient;
    if (params.newName !== undefined) pendingRename.current = params.newName;
    try {
      await store.getState().editMarketplace(params);
      // Reported wherever the user has navigated to: the write landed, and a
      // sheet that moved on is no reason to leave a completed save unreported.
      toasts.push("success", `Saved ${params.newName ?? entry.name}`);
      // A save invalidates the catalog exactly as a Refresh does; the Plugins
      // segment's fold re-asks its own when it stands open, so this browse is
      // the fresh catalog the fold - or an open plugin sheet's description -
      // reads next, keyed by the name the catalog is stored under (the new
      // one on a rename).
      void store.getState().browseMarketplace(params.newName ?? entry.name);
      if (params.newName === undefined) {
        // Seeding is cosmetic - it only normalizes whitespace - but on a
        // sheet the page has moved on it would show this marketplace's name
        // and source under another one's title, with Save armed to rename
        // that one to this.
        if (stillOwnsSheet()) {
          const refreshed = saveStore.getState().marketplaces?.find((m) => m.name === entry.name);
          if (refreshed !== undefined) seed(refreshed);
        }
      } else if (stillOwnsSheet()) {
        onRenamed(entry.name, params.newName);
      } else {
        // The page moved on while the rename was in flight: re-selecting the
        // new name here would re-open this sheet over whatever the user
        // navigated to. Drop the vanish suppression with it - the old name is
        // gone from the store and this sheet no longer owns it.
        pendingRename.current = null;
      }
    } catch (err) {
      pendingRename.current = null;
      const wasBusyRefused = isHubWriteBusy(err);
      const message = wasBusyRefused ? HUB_WRITE_BUSY : errorText(err);
      // Inline only while this sheet still shows the form that caused it; the
      // toast carries the failure either way.
      if (stillOwnsSheet()) setFormError(message);
      toasts.push("error", wasBusyRefused ? HUB_WRITE_BUSY : `Save failed: ${message}`);
    }
  }

  async function handleRefresh(): Promise<void> {
    if (entry === undefined) return;
    try {
      await store.getState().refreshMarketplace(entry.name);
      void store.getState().browseMarketplace(entry.name);
      toasts.push("success", `Refreshed ${entry.name}`);
    } catch (err) {
      toasts.push("error", writeFailureText(err, "Refresh failed"));
    }
  }

  async function handleConfirmRemove(): Promise<void> {
    if (entry === undefined) return;
    const removalName = entry.name;
    const removalClient = connectionClient;
    try {
      await store.getState().removeMarketplace(removalName);
      toasts.push("success", `Removed marketplace ${removalName}`);
      setPendingRemove(false);
      // onClose fires via the entry-vanished effect once the store's updated
      // list lands - no explicit close here.
    } catch (err) {
      const outcome = marketplaceRemovalOutcome(err);
      if (outcome !== undefined) {
        // A late result from a replaced hub no longer describes this sheet's
        // catalog. Leave the current connection's confirmation and list
        // untouched; its own reconciliation will settle them.
        if (connectionStore.getState().client !== removalClient) return;
        // The registry removal already landed. Close the completed confirm and
        // keep this entry from issuing the same removal again while an
        // applied list is reconciled through the normal fetch. An accepted
        // snapshot that already omits the target is the reconciliation, so a
        // retry guard is only needed while the target remains or the list is
        // unavailable.
        const current = store.getState();
        const targetPresent = current.marketplaces?.some((marketplace) => marketplace.name === removalName) ?? false;
        if (current.marketplaces === null || targetPresent) {
          onAppliedRemoval(removalName, removalClient, current.marketplacesPublicationVersion);
          void store.getState().fetchMarketplaces();
        }
        setPendingRemove(false);
        if (outcome.kind === "removed") {
          toasts.push(
            "info",
            `Removed marketplace ${removalName}; the updated list was unavailable, so it is being refreshed.`,
          );
        } else {
          toasts.push(
            "warning",
            "Marketplace removed; clone cleanup failed. Remove the leftover clone files manually.",
          );
        }
      } else {
        // Ordinary failures keep the existing retryable error behavior.
        toasts.push("error", writeFailureText(err, "Remove marketplace failed"));
      }
    }
  }

  return (
    <div ref={focusRoot}>
      <Sheet
        open={open && (entry !== undefined || isAdd)}
        onClose={onClose}
        title={entry?.name ?? "Add marketplace"}
        side={isMobile ? "bottom" : "right"}
        size="wide"
        footer={
          isAdd ? (
            <Button type="submit" form={formId} disabled={!canAdd || busy}>
              Add
            </Button>
          ) : (
            entry !== undefined && (
              <Button onClick={() => void handleSave()} disabled={!canSave}>
                Save
              </Button>
            )
          )
        }
      >
        {(entry !== undefined || isAdd) && draft !== null && (
          <>
            {/* The add sheet's footer Add is this form's submit button
                (type=submit + form association): Enter in a field submits
                the add, as the retired inline form always did. The edit
                sheet keeps the opposite law - its footer Save never
                associates, several fields block implicit submission, and
                the handler below refuses to save - so Enter on an edit is
                never a save path, consistently, for every source kind. */}
            <form
              className={CLASS.sheetForm}
              aria-label={formAriaLabel}
              id={formId}
              onSubmit={(event) => {
                event.preventDefault();
                if (isAdd) void handleAdd();
              }}
            >
              <FormRow
                label={isAdd ? "Name (optional)" : "Name"}
                htmlFor={`${ids}-name`}
                help={isAdd ? "Defaults to the marketplace's own name." : undefined}
              >
                <Input
                  id={`${ids}-name`}
                  value={draft.name}
                  onChange={(event) => update({ name: event.target.value })}
                  disabled={hubWriteBusy}
                  placeholder={isAdd ? "defaults to the marketplace's own name" : undefined}
                />
              </FormRow>
              <MarketplaceSourceFields value={draft} onChange={update} disabled={hubWriteBusy} />
              {isAdd && marketplaceSourceTakesRef(draft.kind) && (
                <FormRow
                  label="Branch or tag (optional)"
                  htmlFor={`${ids}-ref`}
                  help="Defaults to the repository's default branch."
                >
                  <Input
                    id={`${ids}-ref`}
                    value={refValue}
                    onChange={(event) => setRefValue(event.target.value)}
                    placeholder="main"
                    disabled={hubWriteBusy}
                  />
                </FormRow>
              )}
              {sourceTouched && (
                <InlineNotice data-testid="marketplace-refetch-note">
                  Saving re-fetches the marketplace. Installed plugins are unaffected.
                </InlineNotice>
              )}
              {formError !== null && <InlineNotice tone="danger">{formError}</InlineNotice>}
              {readError !== null && (
                <InlineNotice
                  tone="danger"
                  action={
                    <Button
                      type="button"
                      size="sm"
                      disabled={reading}
                      onClick={() => void store.getState().fetchMarketplaces()}
                    >
                      Retry marketplaces
                    </Button>
                  }
                >
                  Could not refresh marketplaces. Your edits are retained. Refresh the list before saving.
                </InlineNotice>
              )}
              {conflict && (
                <InlineNotice
                  action={
                    <div className={CLASS.rowActions}>
                      <Button type="button" variant="quiet" disabled={busy} onClick={() => seed(entry)}>
                        Reload latest
                      </Button>
                      <Button type="button" variant="quiet" disabled={busy} onClick={() => setBaseline(entry)}>
                        Keep my edits
                      </Button>
                    </div>
                  }
                >
                  This source changed elsewhere. Reload its latest values or keep your edits, then Save to apply them.
                </InlineNotice>
              )}
            </form>
          </>
        )}
        {entry !== undefined && (
          <>
            <div className={CLASS.metaList}>
              <PropertyList
                rows={[
                  {
                    label: "Install location",
                    value: (
                      <span
                        data-testid="marketplace-install-location"
                        data-state={entry.installLocation ? undefined : "unfetched"}
                      >
                        {entry.installLocation || "not fetched yet"}
                      </span>
                    ),
                    mono: true,
                  },
                  ...(sourcePin
                    ? [
                        {
                          label: entry.source.sha ? "Pinned to" : "Ref",
                          value: <span data-testid="marketplace-pinned-to">{sourcePin}</span>,
                          mono: true,
                        },
                      ]
                    : []),
                  {
                    label: "Last updated",
                    // Sans by design: the timestamp is prose, not machine
                    // text, and its figures align by the row's tabular flag.
                    value: (
                      <span
                        data-testid="marketplace-last-updated"
                        data-state={entry.lastUpdated > 0 ? undefined : "never"}
                      >
                        {lastUpdatedText(entry.lastUpdated)}
                      </span>
                    ),
                    tabular: true,
                  },
                ]}
              />
            </div>
            <hr className={CLASS.sheetDivider} />
            <div className={CLASS.rowActions}>
              <Button variant="quiet" onClick={() => void handleRefresh()} disabled={busy}>
                Refresh
              </Button>
              <span className={CLASS.actionEnd}>
                <Button variant="dangerQuiet" onClick={() => setPendingRemove(true)} disabled={removeDisabled}>
                  Remove
                </Button>
              </span>
            </div>
          </>
        )}
      </Sheet>
      <ConfirmDialog
        open={pendingRemove && open && entry !== undefined}
        title="Remove marketplace"
        confirmLabel="Remove"
        busy={hubWriteBusy}
        onConfirm={() => void handleConfirmRemove()}
        onCancel={() => setPendingRemove(false)}
      >
        {entry !== undefined ? `Remove marketplace "${entry.name}"? Installed plugins from it are unaffected.` : ""}
      </ConfirmDialog>
    </div>
  );
}
