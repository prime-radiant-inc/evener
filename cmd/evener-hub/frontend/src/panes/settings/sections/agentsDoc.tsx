// This editor replaces the selected host's personal file. Revert returns
// to the edit baseline. Load current adopts the file the store last saw.
//
// `baseline` is the content the draft was last synced to; `dirty` is
// draft !== baseline. A hub push (the `doc` subscription) syncs the draft
// while it is clean, and adopts a document that already equals the draft as
// the new baseline. A push whose content matches neither the baseline
// nor the draft while dirty is someone else's write, and flips `stale` -
// this client's own save lands with content equal to the draft, so it never
// reads as stale.

import { friendlyErrorMessage, LOCAL_HOST } from "@evener/appwire-client";
import { useEffect, useLayoutEffect, useState } from "react";
import { agentsDocStoreForHost, useAgentsDocStoreForHost } from "../../../stores/agentsDoc";
import { Button, InlineNotice, Textarea, useToasts } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./agentsDoc.module.css";
import { editorDrafts } from "./editorDrafts";
import { HostScopedSurface } from "./hostScopedSurface";
import { SectionGate } from "./sectionGate";
import { Code } from "./settingsField";
import { useHostScopedLoad } from "./useConnectedEffect";

const CLASS = {
  root: requireClass(styles.root, "agentsDoc.module.css", "root"),
  help: requireClass(styles.help, "agentsDoc.module.css", "help"),
  actions: requireClass(styles.actions, "agentsDoc.module.css", "actions"),
};

export interface AgentsDocSectionProps {
  /** Unused - kept so this component's signature matches every other
   * dispatched settings section (see Settings.tsx's SECTION_COMPONENTS map). */
  sectionId: string;
  /** The host whose own AGENTS.md this section edits (component 07b).
   * Defaults to the local hub, so a direct render is today's local section. */
  host?: string;
}

export function AgentsDocSection({ host = LOCAL_HOST }: AgentsDocSectionProps) {
  // The AGENTS.md store for the selected host: the controller's own singleton
  // for the local hub, a per-host instance whose reads/writes go through
  // evener/host/request for a remote one.
  const store = agentsDocStoreForHost(host);
  const doc = useAgentsDocStoreForHost(host, (s) => s.doc);
  const loading = useAgentsDocStoreForHost(host, (s) => s.loading);
  const error = useAgentsDocStoreForHost(host, (s) => s.error);
  const memory = editorDrafts(store);
  const cached = memory?.instructions;
  const [draft, setDraft] = useState(cached?.text ?? "");
  const [baseline, setBaseline] = useState<string | null>(cached?.baseline ?? null);
  const [stale, setStale] = useState(false);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const toast = useToasts();

  // Reconnects are the store's business (stores/agentsDoc.ts refetches on
  // every one); this is the mount read, which useHostScopedLoad also re-issues
  // when the selected host comes BACK rather than only when it changes. The
  // content-keyed effect below is what keeps any of them from taking a dirty
  // draft with it: this section renders from the store's own state, so a
  // re-read never unmounts the editor.
  useHostScopedLoad(host, () => store.getState().fetch(), [store]);

  // The editor's draft belongs to the host it was loaded from: switching hosts
  // hands the section the new host's store, so the previous host's draft and
  // baseline are dropped rather than shown against the new host's document.
  //
  // Cleared DURING render, not from an effect, which is what makes the commit
  // that swaps the store the first one that renders the new host: the two have
  // to be atomic, because the document-sync effect below runs in that same
  // commit and reads `draft` and `baseline` as this render closes over them. An
  // effect-based reset lands a commit too late, so that sync reads them still
  // belonging to the host the user left - and then either reads the new host's
  // cached document as "changed on disk" and blanks the editor under a
  // spurious warning, or, when that document happens to equal the old draft,
  // adopts it as the baseline while the reset empties the draft, arming Save
  // over an empty body. Keyed on the store rather than on `doc`, so a `changed`
  // broadcast mid-edit is still not a reason to drop what is being typed.
  const owner = memory ?? store;
  const [editorStore, setEditorStore] = useState(owner);
  if (editorStore !== owner) {
    setEditorStore(owner);
    setDraft(cached?.text ?? "");
    setBaseline(cached?.baseline ?? null);
    setStale(false);
    setSaveError(null);
  }

  const [path, setPath] = useState(cached?.path);
  if (doc && doc.path !== path) {
    setPath(doc.path);
    if (cached?.path !== doc.path) {
      setDraft(doc.content);
      setBaseline(doc.content);
      setStale(false);
    }
  }

  // biome-ignore lint/correctness/useExhaustiveDependencies: doc and its owner trigger the sync; draft and baseline are read at that moment, not watched
  useEffect(() => {
    if (doc === null) return;
    if (baseline === null || draft === baseline) {
      setDraft(doc.content);
      setBaseline(doc.content);
      setStale(false);
      return;
    }
    // A document that equals the draft is what the editor already holds, so
    // there is nothing to warn about and nothing left to save.
    if (doc.content === draft) {
      setBaseline(doc.content);
      setStale(false);
      return;
    }
    if (doc.content !== baseline && doc.content !== draft) setStale(true);
  }, [doc, owner]);

  const dirty = baseline !== null && draft !== baseline;

  useLayoutEffect(() => {
    if (!memory || !doc) return;
    if (baseline !== null && draft !== baseline) memory.instructions = { path: doc.path, text: draft, baseline };
    else delete memory.instructions;
  }, [memory, doc, draft, baseline]);

  async function handleSave(): Promise<void> {
    const sent = draft;
    setSaving(true);
    setSaveError(null);
    try {
      const saved = await store.getState().save(sent);
      // The store resolves a save with whatever document is newer than the
      // write when one landed behind it, so a save that comes back holding
      // something other than what it sent was overwritten on its way in -
      // the file moved under the user and the notice has to stay up. The
      // reference is the store's own document rather than the resolved value:
      // a response from a client the store has since replaced never lands
      // there, so it can be older than what the replacement already fetched.
      const authoritative = store.getState().doc?.content ?? saved.content;
      setBaseline(authoritative);
      if (authoritative === sent) {
        if (memory?.instructions?.text === sent && memory.instructions.path === saved.path) delete memory.instructions;
        setStale(false);
        toast.push("success", "Saved AGENTS.md");
      } else {
        setStale(true);
        toast.push(
          "warning",
          "Saved AGENTS.md, but it changed on disk since. Review the current copy before saving again.",
        );
      }
    } catch (err) {
      setSaveError(friendlyErrorMessage(err));
    } finally {
      setSaving(false);
    }
  }

  function handleRevert(): void {
    if (baseline !== null) setDraft(baseline);
    setSaveError(null);
  }

  function handleLoadCurrent(): void {
    if (doc === null) return;
    setDraft(doc.content);
    setBaseline(doc.content);
    setStale(false);
    setSaveError(null);
  }

  // The store has already flattened the rejection to text, and for a file
  // editor that text IS the fix - "permission denied", "is a directory" -
  // so it goes to the user as it stands (inrepo.tsx does the same).
  if (doc === null) return <SectionGate loading={loading} error={error && `Failed to load: ${error}`} />;

  return (
    <div className={CLASS.root}>
      <p className={CLASS.help}>
        New Evener sessions read these instructions before project files. Resuming usually keeps the original prompt.
        Save replaces the whole file with mode 0644. Keep secrets out.
        <span className={styles.path}>
          Stored at <Code>{doc.path}</Code>
        </span>
      </p>
      <Textarea
        aria-label="AGENTS.md contents"
        value={draft}
        onChange={(event) => setDraft(event.target.value)}
        minLines={16}
        autoGrow
        monospace
        disabled={saving}
        placeholder="# Personal instructions"
      />
      {stale && (
        <InlineNotice
          action={
            <Button size="sm" variant="quiet" onClick={handleLoadCurrent}>
              Load current
            </Button>
          }
        >
          AGENTS.md changed on disk while you were editing.
        </InlineNotice>
      )}
      {/* A refetch that failed leaves `doc` where it was, so the editor is
          showing a copy it can no longer confirm. Save stays enabled: a
          reload that failed because the hub is unreachable fails a save the
          same way, and disabling it would only trap the draft. The way out
          rides the notice, as "Load current" does above: the next read often
          succeeds, and waiting for a reconnect to fire one is not a fix. */}
      {error !== null && (
        <InlineNotice
          tone="danger"
          action={
            // The store lands its own failure in `error` above; the rejection is
            // caught only so it never surfaces as an unhandled one.
            <Button
              size="sm"
              variant="quiet"
              onClick={() =>
                void store
                  .getState()
                  .fetch()
                  .catch(() => {})
              }
            >
              Reload
            </Button>
          }
        >
          Couldn't reload AGENTS.md: {error}. The editor shows the last copy it loaded; saving would overwrite anything
          changed on disk since.
        </InlineNotice>
      )}
      {saveError !== null && <InlineNotice tone="danger">Save failed: {saveError}</InlineNotice>}
      <div className={CLASS.actions} data-dirty={dirty || undefined}>
        <Button onClick={() => void handleSave()} disabled={!dirty || saving}>
          Save
        </Button>
        <Button variant="quiet" onClick={handleRevert} disabled={!dirty || saving}>
          Revert
        </Button>
        {dirty && <span>Unsaved · {host}</span>}
      </div>
    </div>
  );
}

/** AgentsDocHostScope is the AGENTS.md settings section scoped to the settings
 * route's selected host (component 07b): the one shared HostPicker plus
 * AgentsDocSection, which reads and writes that host's own file through
 * evener/host/request. Local renders today's section byte-for-byte. */
export function AgentsDocHostScope({ sectionId }: AgentsDocSectionProps) {
  return <HostScopedSurface>{(host) => <AgentsDocSection sectionId={sectionId} host={host} />}</HostScopedSurface>;
}
