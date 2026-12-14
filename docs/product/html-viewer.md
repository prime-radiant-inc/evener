# HTML snapshot viewer policy

The default authenticated `GET /api/html-displays/{qualifiedSessionRef}/{displayID}` returns the original source as `text/plain` with `nosniff`, a sandbox CSP, no subresource loading, no referrer and no caching. Callers authorize snapshot access before writing the response. The route requires the local session’s Git pin and matching metadata on a successful `display_html` tool-result record. Host-qualified reads use `evener/htmlDisplay/read` on that host; an unavailable owner never falls back to a local file.

An open web transcript retries a failed preview read when the owning host reconnects or you reopen the snapshot disclosure. It retries only on that host and preserves the state of working previews.

Clear closes the previous session’s expanded preview and releases its viewer. The conversation stays mounted and keeps its subscription. Preview reads use the replacement session’s ID on the same host, because the session owns the snapshot pins.

## Local interactive preview

Set `EVENER_HTML_INTERACTIVE=1` on a **local preview hub** to opt into executing snapshots in browsers before comprehensive egress qualification. The switch applies to the whole hub. Leave it unset for shared hubs, untrusted snapshots or sessions that require a verified offline boundary. Removing it and restarting restores inert reads for newly loaded pages. Close existing previews as well. Native and older clients retain the source representation.

When the authenticated source response advertises `X-Evener-HTML-Interactive: 1`, the web transcript embeds the authorized `?viewer=1` document. Without that header the transcript displays inert source. The trusted viewer holds the source only as base64 text and mounts it in a child `srcdoc` with `sandbox="allow-scripts"` (opaque origin), no referrer and no visible app bridge. Its HTTP CSP denies network resources, nested frame URLs, connections, objects, workers and forms, with inline scripts/styles and local data media permitted, and its `Connection-Allowlist` denies every connection destination. The child inherits that HTTP policy and receives a host-owned CSP before app markup. The chat CSP does not change.

Before any snapshot markup enters a frame, the envelope mounts a temporary opaque child with the same sandbox and inherited policy and probes a no-ICE-server WebRTC offer. Only a `connection-allowlist` report carrying an enforcing denial from that child lets the snapshot render. The envelope then removes the temporary child and its message listener. A negative answer replaces the viewer body with the stated reason and the literal source as soon as it arrives, and silence falls back the same way, so the author document never runs. Qualification rests on the browser's own response rather than a platform, brand or build version. Direct top-level visits do not initialize the app.

Expand shows the selected snapshot beside the conversation on desktop or full-screen on a phone. Returning restores transcript scroll and focus. [SnapshotWorkspace](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/SnapshotWorkspace.tsx) preserves the running app with an atomic DOM move where available. Browsers without `moveBefore` can keep the live frame in its mounted transcript row and use a manual popover to display it in the expanded desktop area; a phone moves the frame into its dialog instead, since a popover anchored in the transcript row would sit outside the active dialog. Moving the frame can restart the same snapshot.

The Playwright check uses a benign counter to exercise the production visible envelope, its opaque origin, layout resizing and source fallback, plus a local receiver that proves denied author connections against a working benign control and the absent and report-only allowlist fallbacks. Engines that cannot emit the connection report show source; installed Chrome with withheld user-agent hints proves the enforced render. It is not an egress audit: WebRTC, DNS, navigation and other browser-managed channels have not been comprehensively qualified. Desktop WebKit is not evidence about iOS WKWebView. Use independent network isolation when necessary.

Run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 -v ./cmd/evener-hub/internal/htmlviewer` with frontend dependencies and Playwright browsers installed. Set `EVENER_CHROMIUM_PATH`, `EVENER_FIREFOX_PATH` or `EVENER_WEBKIT_PATH` to select installed executables.

Native wrapper clients keep source-only viewing.

A local hub launch retains its project identity when it passes the project’s default state directory explicitly. Custom state directories do not gain project ownership from the working directory.

Eligible sessions send the display tool parameters in the model’s initial tool schema, including for providers that constrain generation to those parameters.
