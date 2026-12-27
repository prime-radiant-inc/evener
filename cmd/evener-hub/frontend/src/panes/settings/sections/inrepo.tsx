import type { LaunchConfigResolved, RepoLaunchConfigStatus } from "@evener/appwire-client";
import { friendlyErrorMessage } from "@evener/appwire-client";
import { useEffect, useRef, useState } from "react";
import { launchConfigStoreForHost } from "../../../stores/launchConfig";
import surfaceStyles from "../../../styles/surface.module.css";
import { Button, CodeBlock, InlineNotice, Loader } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./inrepo.module.css";
import { useHostScopedLoad, useLaunchConfigRefresh } from "./useConnectedEffect";

const CLASS = {
  root: requireClass(styles.root, "inrepo.module.css", "root"),
  help: requireClass(styles.help, "inrepo.module.css", "help"),
  status: requireClass(styles.status, "inrepo.module.css", "status"),
  note: requireClass(styles.note, "inrepo.module.css", "note"),
  hash: requireClass(styles.hash, "inrepo.module.css", "hash"),
};

type Status =
  | { phase: "empty" }
  | { phase: "loading" }
  | { phase: "error"; message: string }
  | { phase: "resolved"; repo: RepoLaunchConfigStatus | undefined; others: OtherFile[] };

interface OtherFile {
  file: "launch.local.toml" | "mcp.json";
  purpose: string;
  status: RepoLaunchConfigStatus;
}

/** The project's other configuration files, leaving out any it doesn't have. */
function otherFiles(resolved: LaunchConfigResolved): OtherFile[] {
  const files = [
    { file: "launch.local.toml" as const, purpose: "Settings for this copy of the project.", status: resolved.local },
    ...[resolved.mcp, ...(resolved.namedMcp ?? [])].map((status) => ({
      file: "mcp.json" as const,
      purpose: "MCP servers. Each one is a command or web address that sessions here connect to.",
      status,
    })),
  ];
  return files.flatMap(({ status, ...rest }) => (status && status.trust !== "absent" ? [{ ...rest, status }] : []));
}

/** A file's path relative to the project directory, or whole when it lies outside. */
function pathInProject(path: string, cwd: string): string {
  const prefix = `${cwd.trim().replace(/\/+$/, "")}/`;
  return path.startsWith(prefix) ? path.slice(prefix.length) : path;
}

const TRUST_NOTE: Record<string, string> = {
  untrusted: "Untrusted — review and approve below.",
  changed: "Trusted before, but the file has changed. Review and approve again.",
  rejected: "Previously rejected. Trust to apply.",
};

export function RepositoryConfigSection({ host, cwd }: { host: string; cwd: string }) {
  return <RepositoryConfigContent key={JSON.stringify([host, cwd])} host={host} cwd={cwd} />;
}

function RepositoryConfigContent({ host, cwd }: { host: string; cwd: string }) {
  const store = launchConfigStoreForHost(host);
  const [status, setStatus] = useState<Status>({ phase: "empty" });
  const [trustError, setTrustError] = useState<string | null>(null);
  const [trusting, setTrusting] = useState(false);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  async function refresh(target: string, isCancelled: () => boolean): Promise<void> {
    setTrustError(null);
    const trimmed = target.trim();
    if (!trimmed) {
      setStatus({ phase: "empty" });
      return;
    }
    setStatus({ phase: "loading" });
    try {
      const resolved: LaunchConfigResolved = await store.getState().resolve(trimmed);
      if (isCancelled()) return;
      setStatus({ phase: "resolved", repo: resolved.repo, others: otherFiles(resolved) });
    } catch (err) {
      if (isCancelled()) return;
      setStatus({ phase: "error", message: friendlyErrorMessage(err) });
    }
  }

  const { reload } = useHostScopedLoad(host, (_blank, isCancelled) => refresh(cwd, isCancelled), [store, cwd]);

  // A change to the SELECTED host's launch config - the working directory's own
  // launch.toml, or a trust decision made elsewhere - must reach this pane
  // rather than leaving a stale resolution on screen. `reload` re-resolves the
  // working directory the user has committed.
  useLaunchConfigRefresh(host, reload);

  async function handleTrust(hash: string, file?: OtherFile["file"]): Promise<void> {
    setTrusting(true);
    setTrustError(null);
    try {
      await store.getState().trustRepo(cwd.trim(), hash, file);
      if (mounted.current) reload();
    } catch (err) {
      if (!mounted.current) return;
      setTrustError(`Trust failed: ${friendlyErrorMessage(err)}`);
    } finally {
      if (mounted.current) setTrusting(false);
    }
  }

  // Kept local rather than SectionGate/RefreshErrorNotice: one polite region
  // carries the empty, loading, error, and resolved states together with
  // data-state, the loading arm is a labelled Loader, and a failed review
  // retries itself as "Retry repository review".
  return (
    <div className={CLASS.root}>
      <h3 className={`${surfaceStyles.settingsSectionHeading} ${surfaceStyles.settingsSectionHeadingBody}`}>
        Repository settings
      </h3>
      <p className={CLASS.help}>
        Shared through <code>.evener/launch.toml</code>. Review this file before allowing it to configure sessions.
      </p>
      <div
        className={CLASS.status}
        aria-live="polite"
        data-testid="inrepo-status"
        data-state={status.phase === "resolved" ? (status.repo?.trust ?? "absent") : status.phase}
      >
        {status.phase === "empty" && <p className={CLASS.note}>Enter a working directory.</p>}
        {status.phase === "loading" && <Loader label="Loading" />}
        {status.phase === "error" && (
          <InlineNotice
            tone="danger"
            live="off"
            action={<Button onClick={() => reload()}>Retry repository review</Button>}
          >
            Failed to load: {status.message}
          </InlineNotice>
        )}
        {status.phase === "resolved" && <ResolvedStatus repo={status.repo} trusting={trusting} onTrust={handleTrust} />}
        {status.phase === "resolved" &&
          status.others.map(({ file, purpose, status: other }) => (
            <section
              key={other.path}
              aria-label={pathInProject(other.path, cwd)}
              className={CLASS.status}
              data-file={file}
              data-state={other.trust}
            >
              <p className={CLASS.help}>
                <code>{pathInProject(other.path, cwd)}</code>: {purpose}
              </p>
              <ResolvedStatus repo={other} trusting={trusting} onTrust={(hash) => handleTrust(hash, file)} />
            </section>
          ))}
        {trustError && (
          <InlineNotice tone="danger" live="off" data-reason="trust-failed">
            {trustError}
          </InlineNotice>
        )}
      </div>
    </div>
  );
}

function ResolvedStatus({
  repo,
  trusting,
  onTrust,
}: {
  repo: RepoLaunchConfigStatus | undefined;
  trusting: boolean;
  onTrust: (hash: string) => void;
}) {
  if (!repo || repo.trust === "absent") {
    return (
      <p className={CLASS.note}>
        No <code>.evener/launch.toml</code> in this directory.
      </p>
    );
  }

  const { hash } = repo;
  if (!hash) {
    return (
      <>
        <p className={CLASS.note}>Evener can't read this file as settings, so it isn't used. Fix or remove it.</p>
        {repo.preview && <CodeBlock text={repo.preview} fold={false} />}
      </>
    );
  }

  return (
    <>
      {repo.trust === "trusted" ? (
        <p className={CLASS.note}>
          Trusted. Hash <span className={CLASS.hash}>{hash}</span>.
        </p>
      ) : (
        <p className={CLASS.note}>{TRUST_NOTE[repo.trust] ?? repo.trust}</p>
      )}
      {repo.preview && <CodeBlock text={repo.preview} fold={false} />}
      {repo.trust !== "trusted" && (
        <Button type="button" disabled={trusting} onClick={() => onTrust(hash)}>
          Trust this file
        </Button>
      )}
    </>
  );
}
