import type { InstanceEntry, ProviderDescriptor } from "@evener/appwire-client";
import { groupByProvider } from "@evener/appwire-client";
import { Switch } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { formatProviderLabel } from "../settings/sections/credentials/providerLabel";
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
}: {
  instances: InstanceEntry[];
  availableProviders: ProviderDescriptor[];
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
            {formatProviderLabel(
              group.providerId,
              availableProviders.find((provider) => provider.id === group.providerId)?.name,
            )}
          </div>
          <ul className={CLASS.list}>
            {group.instances.map((instance) => {
              const usable = sessionInstanceUsable(instance);
              const enabled = sessionInstanceEnabled(instance, selection, source);
              const models = enabled
                ? instance.models
                    ?.filter((model) => !model.disabled)
                    .map((model) => model.id)
                    .join(", ")
                : undefined;
              return (
                <li key={instance.name}>
                  <Switch
                    label={instance.name}
                    checked={enabled}
                    disabled={!usable}
                    onChange={(next) => onChange(instance.name, next)}
                    description={usable ? models || undefined : <a href="/settings/credentials">disabled</a>}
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
