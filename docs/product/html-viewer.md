# HTML snapshot viewer policy

The default authenticated `GET /api/html-displays/{qualifiedSessionRef}/{displayID}` returns the original source as `text/plain` with `nosniff`, a sandbox CSP, no subresource loading, no referrer and no caching. Callers authorize snapshot access before writing the response. The route requires the local session’s Git pin and matching metadata on a successful `display_html` tool-result record. Host-qualified reads use `evener/htmlDisplay/read` on that host; an unavailable owner never falls back to a local file.

An open web transcript retries a failed preview read when the owning host reconnects or you reopen the snapshot disclosure. It retries only on that host and preserves the state of working previews.

Clear closes the previous session’s snapshot document tab and releases its viewer. The conversation stays mounted and keeps its subscription. Preview reads use the replacement session’s ID on the same host, because the session owns the snapshot pins.

## Interactive preview

Every authenticated snapshot read negotiates the viewer for eligible clients; no deployment setting turns it on or off. An eligible source response stays `text/plain` and advertises `X-Evener-HTML-Interactive: 1`. The web transcript then embeds the authorized `?viewer=1` document, while clients without that header and native wrapper clients keep the source representation.

The embedded viewer runs the exact published version automatically when it loads, including on a return visit. Direct top-level visits do not initialize the app. The trusted viewer decodes the base64 source and passes it to one child frame as `srcdoc`. Only the child interprets the markup. It uses `sandbox="allow-scripts"` (opaque origin), no referrer and no app bridge.

The child inherits the viewer's HTTP Content Security Policy and receives a host-owned policy before app markup. These policies block external resources, nested frame URLs, ordinary web requests, objects, workers and forms while permitting inline scripts and styles and local data media. The chat policy does not change. The viewer also sends a deny-all `Connection-Allowlist` but does not wait for a browser report. Where the browser does not enforce that header, a script could use WebRTC to send snapshot contents or user input elsewhere. Use independent network isolation when offline execution is required.

Inline, the authenticated app fits the reading width and takes its content’s height through load, interaction and reflow, up to two viewport heights; a longer app scrolls within the frame. An app that reacts to its own frame height gets one bounded correction for each applied height, so it settles instead of chasing the two-screen limit, and a later viewport change, content change or width reflow is measured again. The viewer accepts a finite bounded height from its own active child alone.

The disclosure header’s standard Open button opens the exact published version in an ordinary document tab beside the conversation, with the document’s usual close on desktop and Back on a phone. While that tab exists the same button refocuses it rather than starting a second copy, and a newer revision cannot replace it. Closing or using Back returns the app inline at the reader’s place, including scroll moved while the tab was open, and returns focus to the opener where appropriate. Clear and deletion close the previous owner’s document tab and release its frame.

[SnapshotWorkspace](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/SnapshotWorkspace.tsx) keeps one live frame across the transcript row and the tab where the browser can move it atomically. You can move the tab into a separate window even after closing the conversation. The new window adopts the frame, which can restart the app. Closing the tab returns the frame to the transcript if the conversation is still open and releases it otherwise. Without `moveBefore`, a phone keeps the reader mounted but inert behind the document, so the fallback cannot float over it and moves the frame instead, which can restart the app on opening and on Back; the desktop fallback floats the mounted frame over the tab slot instead of moving it.

The Playwright check exercises the production viewer on load and reload, including interaction, opaque origin, resizing and inert direct reads. A local receiver sees the chat's control request but no author `fetch`, including when the allowlist is absent or report-only. Installed Chrome also exercises withheld user-agent hints and extended sizing cases. These checks do not establish that WebRTC, DNS, navigation or other browser-managed traffic is blocked. Desktop WebKit is not evidence about iOS WKWebView.

Run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 -v ./cmd/evener-hub/internal/htmlviewer` with frontend dependencies and Playwright browsers installed. Setting `EVENER_CHROMIUM_PATH` adds the installed Chrome as a fourth build alongside the pinned Chromium, Firefox and WebKit. `EVENER_FIREFOX_PATH` and `EVENER_WEBKIT_PATH` select installed executables for those pinned engine entries.

Native wrapper clients keep source-only viewing.

A local hub launch retains its project identity when it passes the project’s default state directory explicitly. Custom state directories do not gain project ownership from the working directory.

Eligible sessions send the display tool parameters in the model’s initial tool schema, including for providers that constrain generation to those parameters.
