# HTML snapshot viewer policy

The default authenticated `GET /api/html-displays/{qualifiedSessionRef}/{displayID}` returns the original source as `text/plain` with `nosniff`, a sandbox CSP, no subresource loading, no referrer and no caching. Callers authorize snapshot access before writing the response. The route requires the local session’s Git pin and matching metadata on a successful `display_html` tool-result record. Host-qualified reads use `evener/htmlDisplay/read` on that host; an unavailable owner never falls back to a local file.

An open web transcript retries a failed preview read when the owning host reconnects or you reopen the snapshot disclosure. It retries only on that host and preserves the state of working previews.

Clear closes the previous session’s expanded preview and releases its viewer. The conversation stays mounted and keeps its subscription. Preview reads use the replacement session’s ID on the same host, because the session owns the snapshot pins.

## Interactive preview

Every authenticated snapshot read negotiates the viewer for eligible clients; no deployment setting turns it on or off. An eligible source response stays `text/plain` and advertises `X-Evener-HTML-Interactive: 1`. The web transcript then embeds the authorized `?viewer=1` document, while clients without that header and native wrapper clients keep the source representation.

The trusted viewer response embeds the source as base64. Its script decodes the bytes to a string in the trusted document and passes that string as the child frame's `srcdoc`. Markup enters the author frame only after the boundary proof below. The frame uses `sandbox="allow-scripts"` (opaque origin), no referrer and no visible app bridge. Its HTTP CSP denies network resources, nested frame URLs, connections, objects, workers and forms, with inline scripts/styles and local data media permitted, and its `Connection-Allowlist` denies every connection destination. The child inherits that HTTP policy and receives a host-owned CSP before app markup. The chat CSP does not change.

Before any snapshot markup enters a frame, the envelope mounts a temporary opaque child with the same sandbox and inherited policy and probes a no-ICE-server WebRTC offer. Only a `connection-allowlist` report carrying an enforcing denial from that child lets the snapshot render. The envelope then removes the temporary child and its message listener. A negative answer replaces the viewer body with the stated reason and the literal source as soon as it arrives, and silence falls back the same way, so the author document never runs. Qualification rests on the browser's own response rather than a platform, brand or build version. Direct top-level visits do not initialize the app.

Expand shows the selected snapshot beside the conversation on desktop or full-screen on a phone. Returning restores transcript scroll and focus. [SnapshotWorkspace](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/SnapshotWorkspace.tsx) preserves the running app with an atomic DOM move where available. Browsers without `moveBefore` can keep the live frame in its mounted transcript row and use a manual popover to display it in the expanded desktop area; a phone moves the frame into its dialog instead, since a popover anchored in the transcript row would sit outside the active dialog. Moving the frame can restart the same snapshot.

The Playwright check uses a benign counter to exercise the production visible envelope, its opaque origin, layout resizing and source fallback, plus a local receiver that proves denied author connections against a working benign control and the absent and report-only allowlist fallbacks. Engines that cannot emit the connection report show source; installed Chrome with withheld user-agent hints proves the enforced render. It is not an egress audit: WebRTC, DNS, navigation and other browser-managed channels have not been comprehensively qualified. Desktop WebKit is not evidence about iOS WKWebView. Use independent network isolation when necessary.

Run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 -v ./cmd/evener-hub/internal/htmlviewer` with frontend dependencies and Playwright browsers installed. Setting `EVENER_CHROMIUM_PATH` adds the installed Chrome as a fourth build alongside the pinned Chromium, Firefox and WebKit. `EVENER_FIREFOX_PATH` and `EVENER_WEBKIT_PATH` select installed executables for those pinned engine entries.

Native wrapper clients keep source-only viewing.

A local hub launch retains its project identity when it passes the project’s default state directory explicitly. Custom state directories do not gain project ownership from the working directory.

Eligible sessions send the display tool parameters in the model’s initial tool schema, including for providers that constrain generation to those parameters.
