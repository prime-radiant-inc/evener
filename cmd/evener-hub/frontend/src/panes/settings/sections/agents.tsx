import {
  type SettingsOverviewStoreState,
  useRosterOverview,
  useSettingsOverviewStore,
} from "../../../stores/settingsOverview";
import { EmptyState, OpenButton } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./agents.module.css";
import { SectionGate } from "./sectionGate";

// Short descriptions of internal/bundled/agents/*.md. The hub decides
// which agents exist and their order. An external agent can share a name.
const BUILT_IN_ROLES = new Map([
  ["default", "Handles general tasks, from answering questions to changing code."],
  ["doctor", "Investigates problems with Evener sessions, jobs, and watches."],
  ["explorer", "Searches the workspace and reports findings without changing files."],
  ["subagent", "Takes on a delegated task, checks the result, and reports back."],
]);

const CLASS = {
  root: requireClass(styles.root, "agents.module.css", "root"),
  help: requireClass(styles.help, "agents.module.css", "help"),
  row: requireClass(styles.row, "agents.module.css", "row"),
  editor: requireClass(styles.editor, "agents.module.css", "editor"),
  role: requireClass(styles.role, "agents.module.css", "role"),
  list: requireClass(styles.list, "agents.module.css", "list"),
};

export interface AgentsSectionProps {
  /** Unused - kept so this component's signature matches every other
   * dispatched settings section (see Settings.tsx's SECTION_COMPONENTS map). */
  sectionId: string;
  useOverview?: () => SettingsOverviewStoreState;
}

export function AgentsSection({ useOverview = useSettingsOverviewStore }: AgentsSectionProps) {
  const { data, loading, error, fetch, refresh } = useOverview();
  useRosterOverview(fetch, useOverview === useSettingsOverviewStore);

  const agents = data?.agents ?? [];

  return (
    <div className={CLASS.root}>
      {/* The overview store already holds the friendly text (it translates
          the error while it still has its type); converting again would turn
          a hub-reported explanation into the generic fallback. */}
      <SectionGate
        loading={loading || (!data && !error)}
        error={error}
        title="Couldn’t load agents"
        onRetry={() => void refresh()}
      >
        {agents.length === 0 ? (
          <EmptyState title="No agents listed." />
        ) : (
          <>
            {agents.some((agent) => !agent.editPath) && (
              <p className={CLASS.help}>Built-in agent definitions are read-only.</p>
            )}
            <ul className={CLASS.list} aria-label="Agent definitions">
              {agents.map((agent) => {
                const role = !agent.editPath && BUILT_IN_ROLES.get(agent.name);
                return (
                  <li className={CLASS.row} key={agent.name}>
                    <strong>{agent.name}</strong>
                    {!agent.editPath && <p className={CLASS.role}>{role || "Built-in · Read-only"}</p>}
                    {agent.editPath && (
                      <span className={CLASS.editor}>
                        <OpenButton
                          href={agent.editPath}
                          word="Open in editor"
                          label={`Open in editor: ${agent.name}`}
                        />
                      </span>
                    )}
                  </li>
                );
              })}
            </ul>
          </>
        )}
      </SectionGate>
    </div>
  );
}
