// The one place the frontend calls the hub's `evener/git/head` method, shared
// by the surfaces that show a directory's git location:
//
//   - the Spawn pane's branch chip, which needs only the branch
//     (resolveHeadBranch), and
//   - the session location line and the About and hover summaries, which
//     show the repo with the branch and so need the "origin" remote.
//
// Origin is opt-in on the wire: resolveHeadBranch does not ask for it, so the
// hub neither runs the origin lookup nor sends the remote to a caller that
// cannot render it.
//
// Both fail soft: git is not guaranteed present, the directory may not be a
// repo, and the hub may be unreachable. Every failure yields empty values rather
// than a thrown error, so a caller can render "nothing to show" without an error
// path of its own - the same contract the Spawn pane's branch chip has always
// had (floor §1.7).
import type { AppwireClientLike, ThreadModel } from "@evener/appwire-client";
import { hostRequest, SHUT_DOWN_STATUSES } from "@evener/appwire-client";
import { useEffect, useState } from "react";
import { parseRepoIdentity } from "../panes/session/composer/repoRemote";

export interface GitLocation {
  // Branch name, or a detached-HEAD short SHA, or "" when unknown.
  branch: string;
  // The repo's sanitized "origin" remote URL, or "" when unset, unreadable, or
  // not requested.
  originUrl: string;
}

// Frozen, because this one object is returned by reference from every
// empty/error path: a caller that mutated it would corrupt every later "nothing
// to show" result in the app.
const EMPTY: GitLocation = Object.freeze({ branch: "", originUrl: "" });

/** A matching repository can change branches. A different checkout at the
 * same directory cannot supply either half of the recorded Git identity. */
export function sessionGitIdentity(branch: string | undefined, originUrl: string | undefined, local?: GitLocation) {
  const snapshot = parseRepoIdentity(originUrl ?? "");
  const checkout = parseRepoIdentity(local?.originUrl ?? "");
  const sameRepo =
    snapshot &&
    snapshot.host === checkout?.host &&
    snapshot.owner === checkout.owner &&
    snapshot.repo === checkout.repo;
  const agrees = (!branch || branch === local?.branch) && (!originUrl || originUrl === local?.originUrl || sameRepo);
  const repo = snapshot ?? (agrees ? checkout : null);
  return {
    repo: repo ? `${repo.owner}/${repo.repo}` : undefined,
    head: (sameRepo && local?.branch) || branch || (agrees ? local?.branch : undefined),
  };
}

async function requestGitHead(
  client: AppwireClientLike,
  cwd: string,
  includeOrigin: boolean,
  host: string,
): Promise<GitLocation> {
  if (cwd.trim() === "") return EMPTY;
  try {
    const params = includeOrigin ? { cwd, includeOrigin: true } : { cwd };
    // Host scoping (component 07b): a remote working directory's HEAD is read
    // on that host through evener/host/request, never on the controller's own
    // filesystem; "local" keeps the plain call.
    const data = await hostRequest(client, host, "evener/git/head", params);
    return { branch: data.head, originUrl: data.originUrl ?? "" };
  } catch {
    return EMPTY;
  }
}

export async function resolveHeadBranch(
  client: AppwireClientLike,
  cwd: string,
  host: string = "local",
): Promise<string> {
  return (await requestGitHead(client, cwd, false, host)).branch;
}

// The last answer, tagged with the client that answered and the cwd it
// belongs to: a response for a cwd the caller has since left, or one the
// previous hub answered before this client reconnected, must never display
// against the current client or cwd.
interface ResolvedHead {
  client: AppwireClientLike;
  cwd: string;
  location: GitLocation;
}

// Read only while ready and retry after reconnect. Callers gate locality:
// a source-backed session's directory belongs to another host.
export function useGitLocation(client: AppwireClientLike | null, cwd: string, enabled = true): GitLocation {
  const [resolved, setResolved] = useState<ResolvedHead | null>(null);
  useEffect(() => {
    if (!client || !enabled || cwd.trim() === "") return undefined;
    let active = true;
    // Fences a retry's response against an earlier lookup's in the same mount.
    let generation = 0;
    const resolve = () => {
      const mine = ++generation;
      void requestGitHead(client, cwd, true, "local").then((location) => {
        if (active && mine === generation) setResolved({ client, cwd, location });
      });
    };
    if (client.state === "ready") resolve();
    const unwatch = client.onStateChange((state) => {
      if (state === "ready") resolve();
    });
    return () => {
      active = false;
      unwatch();
    };
  }, [client, cwd, enabled]);
  return enabled && resolved !== null && resolved.client === client && resolved.cwd === cwd ? resolved.location : EMPTY;
}

/** Live local sessions follow their checkout. A stopped session keeps its
 * recorded pair; a lookup can only fill a missing fact. */
export function useLocalSessionGit(
  client: AppwireClientLike | null,
  ref: string,
  model: ThreadModel | undefined,
  branch = model?.gitBranch,
): GitLocation {
  const live =
    model &&
    !model.resumeRequired &&
    model.status.type !== "restartRequired" &&
    !SHUT_DOWN_STATUSES.has(model.status.type);
  // A resumable session may run in a checkout unrelated to its original home.
  // Without a recorded home origin there is no evidence that checkout belongs
  // to the project, so probing it would display the runtime repo and branch.
  const divergentOriginlessHome = Boolean(model?.projectDir && model.projectDir !== model.cwd && !model.gitOriginUrl);
  return useGitLocation(
    client,
    model?.cwd ?? "",
    ref.startsWith("local:") && !divergentOriginlessHome && (live || !branch || !model?.gitOriginUrl),
  );
}
