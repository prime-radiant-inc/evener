import type { AppwireClientLike } from "@evener/appwire-client";
import { friendlyLaunchErrorMessage, hostRequest, isLocalHost } from "@evener/appwire-client";
import { useCallback, useEffect, useRef, useState } from "react";
import { useStore } from "zustand";
import { resolveHeadBranch } from "../../shell/gitLocation";
import { navigate } from "../../shell/routing";
import { selectDisplaySources, selectSources } from "../../stores/navigation/selectors";
import { useNavigationStore } from "../../stores/navigation/store";
import type { useToasts } from "../../widgets";
import {
  controllerDefaultDirectory,
  holdDraftSaving,
  namesUnansweredStart,
  reseedSpawnDirectory,
  resumeDraftSaving,
  type SpawnDraft,
} from "./spawnDrafts";
import { CONNECT_ATTACH_TIMEOUT_MS } from "./spawnFormModel";

export interface UseSpawnHostTargetArgs {
  client: AppwireClientLike;
  draft: SpawnDraft;
  source: string;
  setSource: (next: string) => void;
  toasts: ReturnType<typeof useToasts>;
}

export function useSpawnHostTarget({ client, draft, source, setSource, toasts }: UseSpawnHostTargetArgs) {
  const cwd = draft.cwd;
  const busyRef = draft.busyRef;

  // The manifest carries every configured launch source (Component 06a). It is
  // empty until it loads, and in the common single-host case holds only
  // "local" - either way no picker renders, so the existing form is unchanged.
  //
  // Two views of it, deliberately. `sources` is the SETTLED list
  // and owns every decision: the launchable host below, the submitted source,
  // and the write-back; `displaySources` (below) is last-known data for DISPLAY
  // only, so a revalidation cannot make the picker vanish.
  const sources = useNavigationStore(selectSources);
  // A draft may name a host that is no longer launchable: removed from the
  // manifest while the draft lived, or still listed but offline (the hub keeps
  // offline sources in the manifest - only the online flag flips). Both fall
  // back to local rather than submitting a source the hub rejects with
  // "spawn source is not available". The fallback is written back into the
  // draft below so the picker's value and the submitted source never diverge: a
  // stale draft value would otherwise survive the fallback and, when the host
  // came back online, silently flip both the select and the launch target back
  // to it. Affirmatively settling on local cannot rewrite the stale value -
  // selecting "Local" fires no change event while the select already reads
  // local - so the draft, not the remembered host, must carry the choice.
  //
  // An EMPTY manifest is not that evidence.
  // `sources` is empty both while the manifest is in flight (and if its fetch
  // failed) and when the manifest genuinely lists nothing remote, so its
  // emptiness cannot decide the target: reading it as a fallback silently
  // converted a remote draft into a controller launch - the draft kept naming
  // its host while every discovery call and thread/start ran on this one. Until
  // the manifest has named its sources, the draft's own value is the last host
  // that was CONFIRMED (the picker writes it), so it stays the launch AND
  // discovery target until the manifest arrives to confirm or contradict it.
  // This is the same `sources.length > 0` gate component 06b's `submittedSource`
  // reads, so both branches agree on the wire value in every case.
  const chosenSource = sources.find((candidate) => candidate.id === source);
  // A form whose start has no answer yet does not fall back: the machine may have
  // made that session, and only the same request finds it again. Start waits for
  // the machine, or the person chooses another one.
  const keepsStart = useStore(draft.fields, (fields) => namesUnansweredStart(fields, draft.cwd));
  const startHostAway = sources.length > 0 && keepsStart && !isLocalHost(source) && !chosenSource?.online;
  const hostChoice = chosenSource?.online || startHostAway ? source : "local";
  // `sources` is empty both while the manifest loads (and if it never arrives)
  // and when it genuinely lists no remote host, so its emptiness is not
  // evidence the draft's host is gone. Until the manifest lists the sources,
  // the submission carries the draft's own value; only a settled manifest - the
  // same `sources.length > 0` gate the write-back below uses - can confirm the
  // fallback. Reading the loading window as a fallback would start the session
  // locally with no indication while the draft still names a remote host
  // (Component 06b review).
  const submittedSource = sources.length > 0 ? hostChoice : source;
  useEffect(() => {
    // Guarded on a loaded manifest: while the sources are still in flight
    // hostChoice is a provisional "local", and rewriting the draft then would
    // discard a persisted remote host that is merely still loading.
    if (sources.length > 0 && source !== hostChoice) {
      holdDraftSaving(draft);
      setSource(hostChoice);
    }
  }, [draft, sources.length, source, hostChoice, setSource]);

  // The explicit attach trigger (component 06's Connect action). A configured
  // host with no live channel is listed offline and its spawn option is
  // disabled, and every implicit path is attached-only by design (the snapshot
  // walk and the non-explicit thread/list fan-out skip an unattached source),
  // so nothing else the picker does can attach it. This is the one shipped
  // client that issues `evener/host/attach`, the browser-reachable method that
  // dials the host through the manager's Ensure seam. It is fire-and-forget:
  // the hub's attach event flips the manifest's online flag (and invalidates
  // navigation), so success needs no local bookkeeping beyond clearing the
  // pending marker; a failure is surfaced rather than leaving a dead row.
  const [connectingHosts, setConnectingHosts] = useState<ReadonlySet<string>>(() => new Set());
  // The in-flight guard is a ref, not the state above: setConnectingHosts is
  // asynchronous, so two activations in the same tick both read the pre-update
  // `connectingHosts` set and double-dial. The ref is mutated synchronously, so
  // the second activation sees the first one already in flight. The state stays
  // for rendering (the Connect button's disabled state and label).
  const connectingHostsRef = useRef<Set<string>>(new Set());
  const connectHost = useCallback(
    (host: string) => {
      if (isLocalHost(host) || connectingHostsRef.current.has(host)) return;
      connectingHostsRef.current.add(host);
      setConnectingHosts((current) => new Set(current).add(host));
      void client
        .request("evener/host/attach", { host }, { timeoutMs: CONNECT_ATTACH_TIMEOUT_MS })
        .catch((error: unknown) => {
          toasts.push("error", `Connect ${host} failed: ${friendlyLaunchErrorMessage(error)}`);
        })
        .finally(() => {
          connectingHostsRef.current.delete(host);
          setConnectingHosts((current) => {
            if (!current.has(host)) return current;
            const next = new Set(current);
            next.delete(host);
            return next;
          });
        });
    },
    [client, toasts],
  );

  // The display-only view of the same manifest, used by the picker alone:
  // last-known data, so a revalidation (loading/stale) cannot
  // make the picker vanish or the visible host flip to Local while the fresh
  // manifest is in flight.
  const displaySources = useNavigationStore(selectDisplaySources);
  // The select's own value, and its option list: last-known data, so the picker
  // stays visible while the manifest revalidates and keeps showing the host the
  // draft names (only `sources` above may decide the launch target). While the
  // manifest is unsettled a submit carries `source` itself, so the visible
  // choice follows the draft rather than reading the withheld list as "the host
  // is gone". Once settled this is exactly hostChoice, preserving
  // the round-eight preselection and offline fallback unchanged.
  const displaySource = displaySources.find((candidate) => candidate.id === source);
  const displayHostChoice = sources.length > 0 ? hostChoice : (displaySource?.id ?? hostChoice);
  // The one host list is shared by the quiet-row disclosure and the phone
  // Sheet. The manifest labels every source, including the hub itself
  // ("<hostname> (hub)"), so the picker renders those rows directly.
  // A form that waits for a machine the manifest no longer lists still needs the
  // picker, to choose another one.
  const showHostPicker = startHostAway || displaySources.some((candidate) => candidate.id !== "local");
  const displayHostLabel =
    displaySources.find((candidate) => candidate.id === displayHostChoice)?.label ?? displayHostChoice;

  // Scoped by cwd AND host so neither a draft switch nor a host switch can show
  // the previous project's/host's branch while the new evener/git/head request
  // is in flight - or indefinitely after it fails (resolveHeadBranch fails soft
  // to ""). The stamped host is submittedSource, the machine the effect below
  // actually asks, so the readout has to be keyed on that same value: a same-cwd
  // host switch must invalidate the previous host's answer immediately, and
  // while the manifest is unsettled - when hostChoice is a provisional "local"
  // and the draft's own host is what every request is issued against - the
  // readout must keep describing the tree the answer came from rather than
  // blanking until the manifest settles.
  const [branchHead, setBranchHead] = useState<{ cwd: string; host: string; head: string } | null>(null);
  const branch =
    branchHead !== null && branchHead.host === submittedSource && branchHead.cwd === cwd ? branchHead.head : ""; // display-only (floor §1.7)

  // The working directory a new session is seeded with belongs to the machine
  // the session starts on - the cwd half of the same owner model the create
  // dialog above, the branch readout, and the plugin/model gates follow. A
  // change of the host the form targets re-resolves it over the SELECTED host
  // alone: that host is asked whether it has the directory, and only a refusal
  // re-seeds it from that host's own default - its home, resolved over itself
  // through evener/path/validate's "~" expansion - or, for the local host, the
  // directory a fresh local mount computes (?dir= prefill, else the sticky
  // global working-dir default), which IS the controller's own resolution. So
  // the controller's default never rides to a host that does not have it, and
  // the form never keeps a path the selected host refused; a path the host DOES
  // have is kept - the host resolved it itself, exactly as the phone's New
  // session does when the project exists on the host it moves to (ruling 17).
  //
  // A host that cannot answer keeps the directory: unknown is not absent, and
  // the submit's own host-routed preflight is the authority on the path then.
  // An unresolved own default (a host refusing "~" too, or naming no directory)
  // leaves no directory at all rather than a foreign one - the picker already
  // opens at the selected host's home in that state.
  //
  // A reconnect is not a switch: only a change of the target host can
  // re-resolve, so a same-host re-read (a manifest revalidation, a re-attach, a
  // pane remount restoring the draft) never discards the directory in the form.
  // A mount is not a switch either: the first run only records, so the rail's
  // ?dir=&host= project-copy prefill keeps the directory it named, and the
  // re-resolution happens only when the person (or a fallback) actually changes
  // the host. And a different draft is not a switch: the re-seed is a property
  // of ONE draft, so a draft change (a directory pick opens that directory's
  // own draft) leaves the newly current draft's own directory and host
  // standing. The ref records the pair, so a late answer can be checked against
  // both the host and the draft it was issued for.
  const cwdHostRef = useRef<{ host: string; draft: SpawnDraft } | null>(null);
  // Every switch's resolution is a NEW question, even when it names a host the
  // form has visited before and the draft is the same object (a round trip
  // A -> B -> A -> B): the issuance counter is what tells an answer apart from
  // an answer to an earlier visit's question. The non-switch runs above must
  // not bump it, so a resolution still in flight for this host and this draft
  // can still land; a draft transition does invalidate it (below) without
  // asking anything.
  const cwdIssuanceRef = useRef(0);
  // The guard belongs to the form INSTANCE and dies with it: the draft store is
  // module scope and outlives the pane, so an answer still in flight at unmount
  // must not seed the form a later mount shows for the same draft. Reset at
  // setup (StrictMode runs setup/cleanup/setup) and set in the cleanup, which
  // every run returns so an unmount always cancels.
  const cwdCancelledRef = useRef(false);
  useEffect(() => {
    cwdCancelledRef.current = false;
    const cancel = () => {
      cwdCancelledRef.current = true;
    };
    const previous = cwdHostRef.current;
    cwdHostRef.current = { host: submittedSource, draft };
    if (previous === null) return cancel;
    if (previous.draft !== draft) {
      // A draft transition invalidates whatever was in flight: the same draft
      // object can come back (a directory round trip), and an answer from
      // before the trip must not pass for the return.
      cwdIssuanceRef.current++;
      return cancel;
    }
    if (previous.host === submittedSource) return cancel;
    const issuedFor = submittedSource;
    const issuance = ++cwdIssuanceRef.current;
    // Every answer below is a statement about the machine selected NOW, for the
    // question asked NOW: one that lands after another switch, after the draft
    // moved on, or after this form went away describes a moment the form has
    // left, so it is dropped.
    const superseded = () =>
      cwdCancelledRef.current ||
      cwdIssuanceRef.current !== issuance ||
      cwdHostRef.current?.host !== issuedFor ||
      cwdHostRef.current?.draft !== draft;
    const seedOwnDefault = () => {
      if (isLocalHost(issuedFor)) {
        reseedSpawnDirectory(draft, controllerDefaultDirectory());
        return;
      }
      hostRequest(client, issuedFor, "evener/path/validate", { path: "~", kind: "dir" }).then(
        (result) => {
          if (superseded()) return;
          // `path` is typed non-optional, but evener/host/request hands a remote
          // host's answer back through a cast - an answer missing it (an older
          // host, a malformed one) must seed no directory, never a non-string key
          // in the string-keyed drafts map.
          const home = typeof result.path === "string" && result.path !== "" ? result.path : "";
          reseedSpawnDirectory(draft, home);
        },
        () => {
          if (superseded()) return;
          reseedSpawnDirectory(draft, "");
        },
      );
    };
    hostRequest(client, issuedFor, "evener/path/validate", { path: draft.cwd, kind: "dir" }).then(
      (result) => {
        if (superseded()) return;
        // The selected host itself resolved the directory as one it has.
        if (result.valid) return;
        seedOwnDefault();
      },
      () => {},
    );
    return cancel;
  }, [client, draft, submittedSource]);

  // Selecting a host is never itself an attach request: an online row is
  // already attached (a dial would only be redundant), and an offline row is
  // not selectable, so the Connect control on its row is the single path that
  // reaches an offline host. Both host surfaces share this action.
  function selectHost(id: string): void {
    if (busyRef.current) return;
    setSource(id);
    resumeDraftSaving(draft);
  }

  function openHostsSettings(): void {
    navigate("/settings/hosts");
  }

  // Every catalog and readiness signal this form reads - provider instances,
  // the resolved default model, the harness list, plugin previews, the slash
  // catalog, path validate/browse/create - is fetched from THIS controller. A
  // remote launch instead runs on the selected source's own hub: appsource's
  // RemoteHubSource.StartThread forwards thread/start (clearing the controller's
  // source id) and that hub spawns on ITS host, resolving the model, credentials
  // and plugins from its own configuration. So a controller-local "missing" is
  // not evidence a remote launch cannot succeed, and must not BLOCK it - the
  // remote hub's own thread/start error is the authority.
  const remoteLaunch = submittedSource !== "" && submittedSource !== "local";
  // The selected target's own label for the notices and disclosures that name
  // it; falls back to the raw source id only while no manifest has ever named
  // the host (the display view keeps the label across a revalidation, when the
  // settled list is empty).
  const remoteSourceLabel =
    displaySources.find((candidate) => candidate.id === submittedSource)?.label ?? submittedSource;

  // Branch HEAD resolution (floor §1.7): the readout is read-only, so HEAD is
  // its ONLY source - re-resolved on every working-dir change with no
  // user-edited escape hatch to respect. `active` still guards a late response
  // from a directory the user has already navigated away from.
  useEffect(() => {
    if (cwd.trim() === "") return undefined;
    let active = true;
    resolveHeadBranch(client, cwd, submittedSource).then((head) => {
      if (active) setBranchHead({ cwd, host: submittedSource, head });
    });
    return () => {
      active = false;
    };
  }, [client, cwd, submittedSource]);

  return {
    sources,
    chosenSource,
    startHostAway,
    hostChoice,
    submittedSource,
    connectingHosts,
    connectHost,
    displaySources,
    displayHostChoice,
    showHostPicker,
    displayHostLabel,
    branch,
    remoteLaunch,
    remoteSourceLabel,
    selectHost,
    openHostsSettings,
  };
}
