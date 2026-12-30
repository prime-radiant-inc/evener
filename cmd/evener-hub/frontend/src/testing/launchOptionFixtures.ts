import type { LaunchOption } from "@evener/appwire-client";

export const sessionSpawningOption: LaunchOption = {
  field: "session_spawning",
  wireField: "sessionSpawning",
  label: "Session spawning",
  description:
    "Allow this session to start child sessions. Off by default. A per-launch choice applies only to the session being started; resumed sessions keep their saved state.",
  group: "Agent",
  kind: "boolean",
  perLaunch: true,
  defaultableLayers: ["global"],
  driverSupport: { evener: true },
  builtinDefaultBool: false,
};
