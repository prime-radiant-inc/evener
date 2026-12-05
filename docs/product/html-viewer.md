# HTML snapshot viewer policy

Permission to read a snapshot does not grant permission to run it in the hub's origin. The [hub response writer](../../cmd/evener-hub/internal/htmlviewer/viewer.go) returns the original source as `text/plain` with `nosniff`, a sandbox CSP, no subresource loading, no referrer and no caching. Direct visits receive the same representation as embedded reads. Callers authorize snapshot access **before** writing the response, and must not reinterpret the response as markup.

`display_html` transcript results carry only versioned snapshot metadata. The web transcript reads source from `GET /api/html-displays/{qualifiedSessionRef}/{displayID}` when its conversation row is mounted (including Chat with tool details folded) and displays the response as text in a bounded, scrollable disclosure. Expand shows the selected source beside the conversation on desktop or in a full-screen dialog on a phone. The same text node survives resizing, later displays and scrolling its original row out of view. Returning restores the transcript scroll position and expand control focus. Collapsing and reopening keeps the same source; it never resolves a tool-supplied path or URL.

The authenticated route requires both the local session’s Git pin and matching metadata on a successful `display_html` tool-result record in that session’s retained transcript. An unpublished ref, human-readable tool output, failed result, or another session’s pin cannot authorize a read. Host-qualified reads use `evener/htmlDisplay/read` on that host; an unavailable owner never falls back to a local file.

**No engine is qualified to run user snapshots.** This includes Chromium, Firefox, WebKit and native web views, independent of the session's network permissions. The original source remains available; there is no user-agent override. The chat CSP does not change.

## What the browser check establishes

A loopback-only test server serves the real inert response and, separately, a trusted fixed counter fixture. The fixture places a sandboxed `srcdoc` iframe (`allow-scripts` only) in a trusted document with an HTTP `frame-src 'none'` policy. A host-owned default-deny CSP precedes the fixture markup. No app source is interpolated into trusted markup without escaping. Chromium 143, Firefox 150 and desktop WebKit 26 on Darwin displayed the literal production source and permitted the fixed counter to keep its value while the surrounding frame expanded and collapsed. The counter has an opaque origin.

The request log covers the fixed interaction, **not** every browser network channel. In particular it does not establish that arbitrary scripts cannot initiate WebRTC traffic, DNS resolution, top-level or frame navigation, or other outbound requests. Desktop WebKit is not evidence about iOS WKWebView. Until there is independent enforcement and evidence for the full boundary, keep snapshots inert; a successful CSP header check is not permission to execute them.

With frontend dependencies and Playwright's Chromium, Firefox and WebKit installed, run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 -v ./cmd/evener-hub/internal/htmlviewer`. To check a specific installed build, set `EVENER_CHROMIUM_PATH`, `EVENER_FIREFOX_PATH` or `EVENER_WEBKIT_PATH` to its executable.

`debug_html` validates the reference and inspection parameters on the owner and resolves the same recorded display as a preview read. With no qualified engine it returns `no_compatible_browser`; it does not run JavaScript in the session shell or the hub.
