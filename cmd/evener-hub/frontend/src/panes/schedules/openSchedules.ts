import { navigate } from "../../shell/routing";
// Importing the opener registers the "schedules" pane type (side effect of
// ./index) so the pane is guaranteed registered before route placement opens it.
import "./index";

export function openSchedules(): void {
  navigate("/schedules");
}
