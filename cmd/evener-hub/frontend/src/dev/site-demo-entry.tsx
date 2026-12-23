// The browser workspace as evener.org embeds it: the real AppShell against the
// scripted hub. The page that embeds it owns the color scheme, so the demo takes
// it from the URL at load and from messages afterwards.
import { prefsStore } from "../stores/prefs";
import { mountHarness } from "./mountHarness";
import { createDemoClient, WAITING } from "./site-demo/world";

function followScheme(value: unknown): void {
  if (value === "light" || value === "dark") prefsStore.getState().setTheme(value);
}

followScheme(new URLSearchParams(window.location.search).get("theme"));
window.addEventListener("message", (event) => {
  if (event.origin === window.location.origin) followScheme(event.data?.evenerDemoTheme);
});
window.history.replaceState({}, "", `/s/${encodeURIComponent(WAITING)}`);

const { AppShell } = await import("../shell/AppShell");
mountHarness("site-demo", <AppShell client={createDemoClient()} />);
