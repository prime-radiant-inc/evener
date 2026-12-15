import "./styles/tokens.css";
import "./styles/global.css";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import { consumeAuthFragment, withAuthToken } from "./authToken";
import { captureInstallPrompt } from "./shell/installPrompt";
import { installTouchPinchVeto } from "./shell/pinchVeto";

// Before first paint: the app shell loads lazily behind a blank Suspense
// fallback, and a pinch in that window would zoom a page this veto could no
// longer undo. The veto lives for the page's lifetime, so its remover is
// discarded.
installTouchPinchVeto(window);

// The browser's install offer fires once, early, and never again for this
// page load: capture it before any pane (and the Clients section that shows
// it) exists. The offer lives for the page's lifetime, like the pinch veto.
captureInstallPrompt(window);

const root = document.getElementById("root");
if (!root) throw new Error("index.html is missing the #root element");

async function boot(root: HTMLElement): Promise<void> {
  // /auth hands a candidate token to this origin in the URL fragment. Validate
  // it before replacing a session that already works, then open the app.
  const bootstrapNext = await consumeAuthFragment();
  if (bootstrapNext) window.history.replaceState(null, "", bootstrapNext);

  // The manifest carries the token in start_url, so it is fetched with the
  // capability token rather than a host-scoped cookie.
  const manifestLink = document.querySelector<HTMLLinkElement>('link[rel="manifest"]');
  if (manifestLink) manifestLink.href = withAuthToken("/manifest.webmanifest");

  createRoot(root).render(<App />);
}

void boot(root);
