import { type DocPort, docDownloadURL } from "@evener/appwire-client/docContent";

// The browser's doc seam. The empty origin is the point of it: the page is
// served by the hub, so every /doc URL stays the same-origin path this app has
// always requested, and the auth cookie rides along under same-origin
// credentials exactly as the manifest and every other fetch here does.
// readDocFile takes this as a port, so the shared package names neither the
// fetch global, nor an origin, nor a credentials policy; the host that has a
// cookie jar supplies all three.
export interface PreviewPort extends DocPort {
  version?(session: string, path: string): Promise<string | null>;
}

export const browserDocPort: PreviewPort = {
  async version(session, path) {
    const response = await fetch(docDownloadURL(this.origin, session, path), {
      method: "HEAD",
      credentials: "same-origin",
      cache: "no-store",
      signal: AbortSignal.timeout(5000),
    });
    return response.ok ? response.headers.get("X-Doc-Version") : null;
  },
  origin: "",
  fetch: (url) => fetch(url, { credentials: "same-origin" }),
};
