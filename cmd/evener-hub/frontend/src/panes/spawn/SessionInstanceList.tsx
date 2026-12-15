import type { InstanceEntry, ProviderDescriptor } from "@evener/appwire-client";
import { groupByProvider } from "@evener/appwire-client";
import { navigate } from "../../shell/routing";
import { type ModelCatalogEntry, Switch } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { settingsURL } from "../settings/settingsHost";
import styles from "./advancedOptions.module.css";
import { type SessionInstanceSelection, sessionInstanceEnabled, sessionInstanceUsable } from "./instanceAvailability";

const CLASS = {
  instances: requireClass(styles.instances, "advancedOptions.module.css", "instances"),
  heading: requireClass(styles.instanceHeading, "advancedOptions.module.css", "instanceHeading"),
  group: requireClass(styles.instanceGroup, "advancedOptions.module.css", "instanceGroup"),
  list: requireClass(styles.instanceList, "advancedOptions.module.css", "instanceList"),
};

export function SessionInstanceList({
  instances,
  availableProviders,
  selection,
  source,
  onChange,
  catalogModels = [],
  writesRefused = false,
}: {
  instances: InstanceEntry[];
  availableProviders: ProviderDescriptor[];
  catalogModels?: Pick<ModelCatalogEntry, "provider" | "model">[];
  writesRefused?: boolean;
  selection: SessionInstanceSelection | null;
  source: string;
  onChange: (name: string, enabled: boolean) => void;
}) {
  return (
    <div className={CLASS.instances}>
      <div className={CLASS.heading}>Instances for this session</div>
      {groupByProvider(instances).map((group) => (
        <div className={CLASS.group} key={group.providerId}>
          <div className={CLASS.heading}>
            {availableProviders.find((provider) => provider.id === group.providerId)?.name ?? group.providerId}
          </div>
          <ul className={CLASS.list}>
            {group.instances.map((instance) => {
              const usable = sessionInstanceUsable(instance);
              const enabled = sessionInstanceEnabled(instance, selection, source);
              const models = enabled
                ? catalogModels
                    .filter((model) => model.provider.toLowerCase() === instance.name.toLowerCase())
                    .map((model) => model.model)
                    .join(", ")
                : undefined;
              return (
                <li key={instance.name}>
                  <Switch
                    label={instance.name}
                    checked={enabled}
                    disabled={!usable || writesRefused}
                    onChange={(next) => onChange(instance.name, next)}
                    description={
                      usable ? (
                        models || undefined
                      ) : (
                        <a
                          href={settingsURL("credentials", source)}
                          onClick={(event) => {
                            if (
                              event.button === 0 &&
                              !(event.metaKey || event.ctrlKey || event.shiftKey || event.altKey)
                            ) {
                              event.preventDefault();
                              navigate(settingsURL("credentials", source));
                            }
                          }}
                        >
                          disabled
                        </a>
                      )
                    }
                  />
                </li>
              );
            })}
          </ul>
        </div>
      ))}
    </div>
  );
}
