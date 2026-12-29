// Settings -> Agents (#8): server-rendered, read-only agent roster, overview-
// fed (evener/settings/overview -> data.agents). No add/remove/edit affordance
// in this view - editing happens externally in the linked editor
// (parity-m7-settings.md §8). The overview hook is injectable (`useOverview`)
// so tests can supply a fixture; it defaults to the real
// stores/settingsOverview adapter.
import { type SettingsOverviewStoreState, useSettingsOverviewStore } from "../../../stores/settingsOverview";
import { EmptyState, ListRow, OpenButton } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./agents.module.css";
import { SectionGate } from "./sectionGate";
import { useConnectedEffect } from "./useConnectedEffect";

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
  list: requireClass(styles.list, "agents.module.css", "list"),
};

export interface AgentsSectionProps {
  /** Unused - kept so this component's signature matches every other
   * dispatched settings section (see Settings.tsx's SECTION_COMPONENTS map). */
  sectionId: string;
  useOverview?: () => SettingsOverviewStoreState;
}

export function AgentsSection({ useOverview = useSettingsOverviewStore }: AgentsSectionProps) {
  const { data, loading, error, fetch } = useOverview();

  // fetch caches internally (settingsOverview.ts's own contract), so it's safe
  // to depend on it honestly - a re-mount or an unstable fetch reference
  // re-runs this harmlessly. useConnectedEffect (not a bare useEffect) because
  // stores/settingsOverview.ts requires a connected client the same way
  // credentialsStore/launchConfigStore do - see that hook's own doc comment
  // for the direct-deep-link race this guards against.
  useConnectedEffect(fetch, [fetch]);

  const agents = data?.agents ?? [];

  return (
    <div className={CLASS.root}>
      {/* The overview store already holds the friendly text (it translates
          the error while it still has its type); converting again would turn
          a hub-reported explanation into the generic fallback. */}
      <SectionGate loading={loading} error={error && `Failed to load: ${error}`}>
        {agents.length === 0 ? (
          <EmptyState title="No agents listed." />
        ) : (
          <>
          {agents.some((agent) => !agent.editPath) && (
            <p className={CLASS.help}>Built-in agent definitions are read-only.</p>
          )}
          <ul className={CLASS.list}>
            {agents.map((agent) => (
              <li key={agent.name}>
                <ListRow
                  label={agent.name}
                  meta={agent.editPath ? undefined : BUILT_IN_ROLES.get(agent.name)}
                  action={agent.editPath ? <OpenButton href={agent.editPath} word="open in editor" /> : undefined}
                />
              </li>
            ))}
          </ul>
          </>
        )}
      </SectionGate>
    </div>
  );
}
