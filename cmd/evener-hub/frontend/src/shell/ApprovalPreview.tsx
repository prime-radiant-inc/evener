import type { NavigationSessionSummary } from "@evener/appwire-client";
import { useThreadsStore } from "../stores/threads";

type Approval = Pick<NavigationSessionSummary, "approval_tool" | "approval_target">;

// The full path belongs on the permission card. Keep the identifying end in
// the triage list, including a parent directory when the path is abbreviated.
function shortTarget(path: string, compact: boolean): string {
  if (path.length <= (compact ? 19 : 32)) return path;
  const parts = path.split(/[\\/]/).filter(Boolean);
  const tail = parts.slice(compact ? -1 : -2).join("/");
  const limit = compact ? 19 : 30;
  return tail.length > limit ? `…${tail.slice(-limit)}` : `…/${tail}`;
}

export function approvalPreview({ approval_tool: tool, approval_target: target }: Approval, compact = false) {
  if (!tool && !target) return undefined;
  const path = target && shortTarget(target, compact);
  const verb =
    tool === "write_file" || tool === "write"
      ? "Write"
      : tool === "edit_file" || tool === "edit"
        ? "Edit"
        : tool === "read_file" || tool === "read"
          ? "Read"
          : tool === "shell"
            ? "Shell access to"
            : undefined;
  if (path && verb) return `${verb} ${path}?`;
  if (!tool) return `Access ${path}?`;
  if (!path && verb) return tool === "shell" ? "Allow shell command?" : `Allow file ${verb.toLowerCase()}?`;
  return `Allow ${tool}${path ? ` · ${path}` : ""}?`;
}

export function ApprovalPreview({
  session,
  compact = false,
}: {
  session: NavigationSessionSummary;
  compact?: boolean;
}) {
  const title = useThreadsStore(
    (s) => (s.threads.get(session.ref) ?? s.watchedThreads.get(session.ref))?.pendingAcpPermissions?.[0]?.title,
  );
  return (
    <span title={session.approval_target || title}>
      {approvalPreview(session, compact) ||
        title ||
        (session.project ? `Approval · ${session.project}` : "Approval pending")}
    </span>
  );
}
