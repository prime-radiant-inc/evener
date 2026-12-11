// Registers the "schedules" pane type. Split from SchedulesPane.tsx so this
// module runs registerPane() eagerly while the pane component stays behind a
// lazy() import until opened.
import { lazy } from "react";
import { registerPane } from "../../shell/paneRegistry";

export type SchedulesPaneParams = Record<string, never>;

registerPane<SchedulesPaneParams>({
  id: "schedules",
  title: () => "Schedules",
  component: lazy(() => import("./SchedulesPane")),
  singleton: true,
});
