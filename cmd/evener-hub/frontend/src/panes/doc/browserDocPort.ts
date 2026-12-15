import type { DocPort } from "@evener/appwire-client/docContent";
import { authHeaders } from "../../authToken";

// The browser's doc seam. The empty origin is the point of it: the page is
// served by the hub, so every /doc URL stays the same-origin path this app has
// always requested. The capability token rides as a bearer header; readDocFile
// takes this as a port, so the shared package names neither the fetch global,
// nor an origin, nor a credentials policy.
export const browserDocPort: DocPort = {
  origin: "",
  fetch: (url) => fetch(url, { credentials: "same-origin", headers: authHeaders() }),
};
