import { useEffect, useState } from "react";
import { settingsOverviewStore, useSettingsOverviewStore } from "../../../stores/settingsOverview";
import { Disclosure, PropertyList, type StackedPropertyListRow } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { SectionGate } from "./sectionGate";
import { SESSION_CACHE_HELP, SESSION_CACHE_LABEL, SessionCacheStatus } from "./sessionCacheRow";
import { Code, FieldDim } from "./settingsField";
import styles from "./storage.module.css";

const CLASS = {
  root: requireClass(styles.root, "storage.module.css", "root"),
  help: requireClass(styles.help, "storage.module.css", "help"),
};

function pastCountCopy(count: number): string {
  return `Currently tracking ${count} session${count !== 1 ? "s" : ""}.`;
}

/** Runtime paths, optional past-session index and browser session cache. */
export function StorageSection() {
  const [detailsOpen, setDetailsOpen] = useState(false);
  const data = useSettingsOverviewStore((s) => s.data);
  const loading = useSettingsOverviewStore((s) => s.loading);
  const error = useSettingsOverviewStore((s) => s.error);

  useEffect(() => {
    void settingsOverviewStore.getState().fetch();
  }, []);

  if (!data) {
    return (
      <SectionGate
        loading={loading}
        error={error}
        title="Couldn't load storage settings"
        onRetry={() => void settingsOverviewStore.getState().refresh()}
        skeletonLines={4}
      />
    );
  }

  const hub = data.hub;
  const pastIndex = hub?.pastIndex;

  return (
    <div className={CLASS.root}>
      <PropertyList
        layout="stacked"
        rows={[
          {
            label: SESSION_CACHE_LABEL,
            value: <SessionCacheStatus />,
            help: SESSION_CACHE_HELP,
            rowProps: { "data-field": "session-cache" },
          },
        ]}
      />
      <Disclosure summary="Technical details" open={detailsOpen} onOpenChange={setDetailsOpen}>
        <p className={CLASS.help}>Where the hub stores its configuration, running processes and session index.</p>
        <PropertyList
          layout="stacked"
          rows={
            [
              {
                label: "State directory",
                value: data.storage?.stateDir ?? "",
                help: "Evener derives this path from the project state pattern. The hub can store its token elsewhere.",
                rowProps: { "data-field": "state-dir" },
              },
              {
                label: "Runtime directory",
                value: hub?.runDir ?? "",
                help: "The hub watches this directory for files that identify running sessions.",
                rowProps: { "data-field": "run-dir" },
              },
              {
                label: "Hub config",
                value: <Code>~/.config/evener/hub.toml</Code>,
                help: "Default location. The service can select a different file with XDG_CONFIG_HOME or --config.",
                rowProps: { "data-field": "hub-config" },
              },
              ...(pastIndex !== undefined
                ? [
                    {
                      label: "Past index",
                      value: (
                        <>
                          {pastIndex.path} {pastIndex.size !== undefined && <FieldDim>{pastIndex.size}</FieldDim>}
                        </>
                      ),
                      help: (
                        <>
                          The hub can rebuild this search index. To keep your archive decisions, favorites, and pins,
                          stop writers and back up <Code>past_index_db</Code> with its SQLite companion files.{" "}
                          {pastCountCopy(pastIndex.count ?? 0)}
                        </>
                      ),
                      rowProps: { "data-field": "past-index" },
                    },
                    {
                      label: "Past results per page",
                      value: pastIndex.perPage ?? 0,
                      rowProps: { "data-field": "past-results-per-page" },
                    },
                  ]
                : []),
            ] satisfies StackedPropertyListRow[]
          }
        />
      </Disclosure>
    </div>
  );
}
