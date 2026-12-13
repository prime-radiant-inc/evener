# HTML snapshot viewer policy

The default authenticated `GET /api/html-displays/{qualifiedSessionRef}/{displayID}` returns the original source as `text/plain` with `nosniff`, a sandbox CSP, no subresource loading, no referrer and no caching. Callers authorize snapshot access before writing the response. The route requires the local session’s Git pin and matching metadata on a successful `display_html` tool-result record. Host-qualified reads use `evener/htmlDisplay/read` on that host; an unavailable owner never falls back to a local file.

## Local interactive preview

Set `EVENER_HTML_INTERACTIVE=1` on a **local preview hub** to opt into executing snapshots in browsers before comprehensive egress qualification. The switch applies to the whole hub. Leave it unset for shared hubs, untrusted snapshots or sessions that require a verified offline boundary. Removing it and restarting restores inert reads for newly loaded pages. Close existing previews as well. Native and older clients retain the source representation.

When the authenticated source response advertises `X-Evener-HTML-Interactive: 1`, the web transcript embeds the authorized `?viewer=1` document. Without that header the transcript displays inert source. The trusted viewer decodes base64 source only into a child `srcdoc` with `sandbox="allow-scripts"` (opaque origin), no referrer and no visible app bridge. Its HTTP CSP denies network resources, nested frame URLs, connections, objects, workers and forms, with inline scripts/styles and local data media permitted. The child inherits that HTTP policy and receives a host-owned CSP before app markup. The chat CSP does not change. Direct top-level visits do not initialize the app.

Expand shows the selected snapshot beside the conversation on desktop or full-screen on a phone. Returning restores transcript scroll and focus. [SnapshotWorkspace](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/SnapshotWorkspace.tsx) preserves the running app with an atomic DOM move where available. Browsers without `moveBefore` can keep the live frame in its mounted transcript row and use a manual popover to display it in the expanded area. When neither API is available or the original row is removed, moving the frame can restart the same snapshot.

Browser debug tasks use a **fresh**, hidden instance of the same viewer. It accepts one run from its same-origin parent via a private channel, then sends only script text and a separate one-run reply port into the opaque frame. Only the opaque frame compiles the script; neither the owner daemon nor the hub executes it. Results and diagnostics are untrusted, bounded observations, not evidence of authority. The visible app receives no debug channel or task state.

The Playwright check uses a benign counter to exercise production visible and hidden envelopes, their distinct state, opaque origin, layout resizing and source fallback. It is not an egress audit: WebRTC, DNS, navigation and other browser-managed channels have not been comprehensively qualified. Desktop WebKit is not evidence about iOS WKWebView. Use independent network isolation when necessary.

Run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 -v ./cmd/evener-hub/internal/htmlviewer` with frontend dependencies and Playwright browsers installed. Set `EVENER_CHROMIUM_PATH`, `EVENER_FIREFOX_PATH` or `EVENER_WEBKIT_PATH` to select installed executables.

`debug_html` validates the reference and inspection parameters on the owner and resolves the same recorded display as a preview read. The experimental local browser broker uses the runtime’s authenticated session binding; the caller cannot choose a different session. With `EVENER_HTML_INTERACTIVE=1` and hub authentication enabled, an eligible browser long-polling that conversation can claim one run and return bounded observations before the deadline. Without a waiting browser it returns `browser_unavailable`. For a host-qualified conversation, the controller forwards the browser claim and observation over the authenticated, identified bridge to the attached session owner. Both hubs must opt in and enable authentication. Missing owners, older peers or stale claims never fall back to another hub. Neither the shell nor the hub executes JavaScript.

Native wrapper clients keep source-only viewing. To exercise the browser/owner round trip, run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 -run '^TestHTMLInspectionBrowser$' ./cmd/evener-hub` with Chromium installed.

A local hub launch retains its project identity when it passes the project’s default state directory explicitly. Custom state directories do not gain project ownership from the working directory.

Eligible sessions send the display and debug tool parameters in the model’s initial tool schema, including for providers that constrain generation to those parameters.
