# HTML snapshot viewer policy

The default authenticated `GET /api/html-displays/{qualifiedSessionRef}/{displayID}` returns the original source as `text/plain` with `nosniff`, a sandbox CSP, no subresource loading, no referrer and no caching. Callers authorize snapshot access before writing the response. The route requires the local session’s Git pin and matching metadata on a successful `display_html` tool-result record. Host-qualified reads use `evener/htmlDisplay/read` on that host; an unavailable owner never falls back to a local file.

## Local interactive preview

Set `EVENER_HTML_INTERACTIVE=1` on a **local preview hub** to opt into executing snapshots in browsers before comprehensive egress qualification. The switch is hub-wide, not session-specific; leave it unset for shared hubs, untrusted snapshots or sessions that require a verified offline boundary. Removing it and restarting restores inert reads for newly loaded pages; close existing previews as well. Native/older clients retain the source representation. Browsers without state-preserving DOM moves show the source instead.

When enabled, the source response advertises interactive support. The web transcript embeds the authorized `?viewer=1` document rather than interpreting source in chat. Expand shows the selected display beside the conversation on desktop or full-screen on a phone; returning restores transcript scroll and focus. The trusted viewer decodes base64 source only into a child `srcdoc` with `sandbox="allow-scripts"` (opaque origin), no referrer and no visible app bridge. Its HTTP CSP denies network resources, nested frame URLs, connections, objects, workers and forms, with inline scripts/styles and local data media permitted. The child inherits that HTTP policy and receives a host-owned CSP before app markup. The chat CSP does not change. Direct top-level visits do not initialize the app.

Browser debug tasks use a **fresh**, hidden instance of the same viewer. It accepts one run from its same-origin parent via a private channel, then sends only script text and a separate one-run reply port into the opaque frame. Only the opaque frame compiles the script; neither the owner daemon nor the hub executes it. Results and diagnostics are untrusted, bounded observations, not evidence of authority. The visible app receives no debug channel or task state.

The Playwright check uses a benign counter to exercise production visible and hidden envelopes, their distinct state, opaque origin, layout resizing and source fallback. It is not an egress audit: WebRTC, DNS, navigation and other browser-managed channels have not been comprehensively qualified. Desktop WebKit is not evidence about iOS WKWebView. Use independent network isolation when necessary.

Run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 -v ./cmd/evener-hub/internal/htmlviewer` with frontend dependencies and Playwright browsers installed. Set `EVENER_CHROMIUM_PATH`, `EVENER_FIREFOX_PATH` or `EVENER_WEBKIT_PATH` to select installed executables.

`debug_html` validates the reference and inspection parameters on the owner and resolves the same recorded display as a preview read. The experimental local browser broker uses the runtime’s authenticated session binding; the caller cannot choose a different session. With `EVENER_HTML_INTERACTIVE=1` and hub authentication enabled, an eligible browser long-polling that conversation can claim one run and return bounded observations before the deadline. Without a waiting browser it returns `browser_unavailable`. For a host-qualified conversation, the controller forwards the browser claim and observation over the authenticated, identified bridge to the attached session owner. Both hubs must opt in and enable authentication. Missing owners, older peers or stale claims never fall back to another hub. Neither the shell nor the hub executes JavaScript.

Native wrapper clients keep source-only viewing. To exercise the browser/owner round trip, run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 -run '^TestHTMLInspectionBrowser$' ./cmd/evener-hub` with Chromium installed.

A local hub launch retains its project identity when it passes the project’s default state directory explicitly. Custom state directories do not gain project ownership from the working directory.

Eligible sessions send the display and debug tool parameters in the model’s initial tool schema, including for providers that constrain generation to those parameters.
