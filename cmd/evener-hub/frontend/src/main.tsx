import "./styles/tokens.css";
import "./styles/global.css";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import { captureInstallPrompt } from "./shell/installPrompt";
import { installTouchPinchVeto } from "./shell/pinchVeto";

// Native WebView gesture handling must be ready before the shell mounts.
installTouchPinchVeto(window);

// The browser's install offer fires once, early, and never again for this
// page load: capture it before any pane (and the Clients section that shows
// it) exists. The offer lives for the page's lifetime, like the pinch veto.
captureInstallPrompt(window);

const root = document.getElementById("root");
if (!root) throw new Error("index.html is missing the #root element");
createRoot(root).render(<App />);
