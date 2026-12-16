package htmlviewer

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
)

const counter = `<button id="counter" onclick="this.value=Number(this.value)+1" value="0">+</button>`

func TestInertSnapshot(t *testing.T) {
	source := []byte(counter)
	w := httptest.NewRecorder()
	Write(w, source)
	if !bytes.Equal(w.Body.Bytes(), source) || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("snapshot was not served verbatim as inert text")
	}
}

func TestViewerAllowlistHeader(t *testing.T) {
	w := httptest.NewRecorder()
	Serve(w, httptest.NewRequest(http.MethodGet, "/display?viewer=1", nil), []byte(counter))
	if got := w.Header().Get("Connection-Allowlist"); got != "();report-to=evener-audit" {
		t.Fatalf("viewer connection allowlist = %q", got)
	}
}

// The seat nests the frame one div deep and scrolls inside a bounded row,
// matching how the workspace portals the live frame into its slot.
const chatPage = `<!doctype html><style>iframe{display:block;width:100%%;height:min(var(--snapshot-height,100px),200dvh);border:0}main.expanded iframe{height:80vh}</style><main><button onclick="this.parentElement.classList.toggle('expanded')">Expand</button><div style="overflow-y:auto;block-size:100vh"><div id="seat"><div><iframe title="Viewer" src="%s"></iframe></div></div></div></main><button id="control" onclick="fetch('/receiver').then(() => this.dataset.control = 'ok')">Control</button>%s<script>var frame = new URLSearchParams(location.search).get("frame"); if (frame) document.querySelector("#seat iframe").style.height = frame + "px";</script>`

// The chat page's width control narrows the seat, and the foreign control posts
// a valid bounded hint into the viewer from the chat window instead of the
// mounted author frame.
const chatControls = `<button id="width" onclick="var s=document.getElementById('seat');s.style.width=s.style.width?'':'240px'">Width</button><button id="foreign" onclick="document.querySelector('#seat iframe').contentWindow.postMessage({type:'snapshot-size',height:500},'*')">Foreign</button><button id="frame500" onclick="document.querySelector('#seat iframe').style.height='500px'">Frame 500</button>`

// The sizing apps give the live frame a deterministic extent, so the browser
// check can assert the frame follows author content instead of its caps.
const flowApp = `<style>body{margin:20px}button{display:block;height:30px;margin:0}#flow{height:250px;margin:0}#tall{margin:0}</style>` +
	counter +
	`<div id="flow"></div>` +
	`<button id="toggle" onclick="var t=document.getElementById('tall');if(t)t.remove();else{t=document.createElement('div');t.id='tall';t.style.height='600px';document.body.appendChild(t)}">toggle</button>` +
	`<button id="noise" onclick="parent.postMessage('noise','*');parent.postMessage(7,'*');parent.postMessage({type:'snapshot-size',height:1e9},'*');parent.postMessage({type:'snapshot-size',height:-4},'*');parent.postMessage({type:'snapshot-size',height:'900'},'*')">noise</button>`

const viewportApp = `<style>html,body{margin:0;height:100%}#game{height:100%}</style>` + counter + `<div id="game"></div>`

const tallApp = `<style>html,body{margin:0}#long{height:3000px;margin:0}</style>` + counter + `<div id="long"></div>`

// A fixed-position root leaves no in-flow height, so only its margins would be
// measurable.
const fixedApp = `<style>body{margin:8px}#fixed{position:fixed;inset:0}</style><div id="fixed">` + counter + `</div>`

// The flexible block shrinks as the frame grows, so a height-only feedback loop
// alternates between the content height and the frame height.
const loopApp = `<style>html,body{margin:0}button{display:block;height:30px;margin:0}#flex{height:calc(600px - 100vh)}</style>` +
	counter + `<div id="flex"></div>`

// The square follows the frame width, so narrowing the seat must re-measure the
// author content.
const reflowApp = `<style>html,body{margin:0}button{display:block;height:30px;margin:0}#square{width:100%;aspect-ratio:1}</style>` +
	counter + `<div id="square"></div>`

// Height media queries make the author content a function of the frame height
// at a constant width, so following each applied hint would alternate sizes.
const mediaApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#m{margin:0}@media (max-height:249px){#m{height:500px}}@media (min-height:250px) and (max-height:499px){#m{height:200px}}@media (min-height:500px){#m{height:300px}}</style>` +
	counter + `<div id="m"></div>`

// The author collapses its own content when the frame reaches 500px, so a real
// mutation coincides with the height change.
const collapseApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#box{height:500px;margin:0}</style>` +
	counter + `<div id="box"></div>` +
	`<script>addEventListener("resize", () => { if (innerHeight === 500 && !window.__collapsed) { window.__collapsed = 1; document.getElementById("box").style.height = "400px"; } })</script>`

// The author resizes an in-flow block from its own resize handler, so each
// applied hint also mutates the document.
const resizeLoopApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#flex{margin:0}</style>` +
	counter + `<div id="flex"></div>` +
	`<script>const flex = document.getElementById("flex"); const fit = () => { flex.style.height = (600 - innerHeight) + "px" }; fit(); addEventListener("resize", fit)</script>`

// The content shrinks once the frame crosses a height breakpoint, so the capped
// applied hint is not the requested size and following the next shrink cycles.
const ceilingApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#m{margin:0}@media (max-height:699px){#m{height:2200px}}@media (min-height:700px){#m{height:300px}}</style>` +
	counter + `<div id="m"></div>`

// A height-only resize handler mutates the flow above the cap at small heights
// and short at large ones, so the capped applied size never matches the extent
// that produced the mutation and following each applied hint cycles.
const resizeCeilingApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#box{margin:0;height:2200px}</style>` +
	counter + `<div id="box"></div>` +
	`<script>const box = document.getElementById("box"); addEventListener("resize", () => { box.style.height = (innerHeight < 700 ? 2200 : 300) + "px" })</script>`

// Three height bands driven from a resize handler make each applied hint land
// in a new band, so the frame settles only if corrections are bounded.
const bandsApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#flex{margin:0}</style>` +
	counter + `<div id="flex"></div>` +
	`<script>const flex = document.getElementById("flex"); const fit = () => { flex.style.height = (innerHeight < 250 ? 500 : innerHeight < 500 ? 170 : 300) + "px" }; fit(); addEventListener("resize", fit)</script>`

// The inserted rule changes the block height through CSSOM alone: no DOM
// mutation, resource load, or width change reaches the tracker.
const insertRuleApp = `<style id="sheet">html,body{margin:0}button{display:block;height:30px;margin:0}#block{margin:0;height:100px}</style>` +
	counter + `<div id="block"></div>` +
	`<button id="grow" onclick="const s = document.getElementById('sheet').sheet; s.insertRule('#block{height:300px}', s.cssRules.length)">grow</button>`

// The author collapses its content at the same moment the frame reaches the
// requested height, so no distinct outstanding request marks the change.
const collapseRequestApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#box{height:470px;margin:0}</style>` +
	counter + `<div id="box"></div>` +
	`<script>addEventListener("resize", () => { if (innerHeight === 500 && !window.__collapsed) { window.__collapsed = 1; document.getElementById("box").style.height = "370px"; } })</script>`

// The author shrinks its content in a later resize at a height that differs
// from the size its previous correction reported, so the shrink must report.
const carriedApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#box{margin:0;height:970px}</style>` +
	counter + `<div id="box"></div>` +
	`<script>const box = document.getElementById("box"); addEventListener("resize", () => { if (innerHeight === 500) box.style.height = "570px"; else if (innerHeight === 700) box.style.height = "420px" })</script>`

// A marginless handler sets a block to the frame height, so every applied hint
// adds the toolbar to the next measurement and repeats the same delta.
const ratchetApp = `<style>html,body{margin:0}button{display:block;height:30px;margin:0}#box{margin:0}</style>` +
	counter + `<div id="box"></div>` +
	`<script>const box = document.getElementById("box"); const fit = () => { box.style.height = innerHeight + "px" }; fit(); addEventListener("resize", fit)</script>`

// A toolbar above a viewport-relative block makes the author's growth exceed
// the viewport delta, so each applied hint asks for more than it was given.
const ratioApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#box{margin:0;height:110vh}</style>` +
	counter + `<div id="box"></div>`

// The fractional block makes the posted extent differ from the frame's integer
// viewport, so an applied height must match within a sub-pixel.
const fractionalRatioApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#box{margin:0;height:calc(200vh + 0.25px)}</style>` +
	counter + `<div id="box"></div>`

// The author grows its content as the seat height changes and shrinks it at a
// later height, so a guard armed by the growth would drop the real shrink.
const staleGrowthApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#box{margin:0;height:1970px}</style>` +
	counter + `<div id="box"></div>` +
	`<script>const box = document.getElementById("box"); addEventListener("resize", () => { if (innerHeight === 1400) box.style.height = "2070px"; else if (innerHeight === 1500) box.style.height = "1170px" })</script>`

// The author grows when the seat reaches the height its first measurement
// reported and shrinks at a later height, so the growth must not outlive the
// measurement where the applied size settled.
const staleGrewApp = `<style>html,body{margin:0;overflow:hidden}button{display:block;height:30px;margin:0}#box{margin:0;height:470px}</style>` +
	counter + `<div id="box"></div>` +
	`<script>const box = document.getElementById("box"); addEventListener("resize", () => { if (innerHeight === 500) box.style.height = "570px"; else if (innerHeight === 700) box.style.height = "420px" })</script>`

func dataImage(height int) string {
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="%d"><rect width="10" height="%d"/></svg>`, height, height)
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg))
}

// The picture swaps a small image for a tall one when the emulated scheme turns
// dark, so the author's overflow changes through a load alone: no DOM mutation,
// and the viewport-sized root keeps its box. The small initial image keeps the
// flow inside the viewport, leaving no resize measure pending.
var imageApp = `<style>html,body{margin:0;height:100%}button{position:absolute;top:0;height:30px;margin:0}</style>` + counter +
	`<picture><source media="(prefers-color-scheme: dark)" srcset="` + dataImage(640) + `"><img src="` + dataImage(10) + `" alt=""></picture>`

// The dashboard root fills the frame and reserves its scrollbar gutter, so a
// delayed class-driven height transition changes the body without resizing the
// root. The body's final size is only available when the transition ends.
const dashboardStyle = `<style>html{height:100%;scrollbar-gutter:stable}body{margin:0}button{display:block;height:30px;margin:0}#panel{height:120px;transition:height 120ms ease 100ms}html.open #panel{height:900px}</style>` +
	counter +
	`<button id="toggle" onclick="document.documentElement.classList.toggle('open')">toggle</button>` +
	`<div id="panel"></div>`

const dashboardGrowApp = dashboardStyle
const dashboardShrinkApp = `<script>document.documentElement.classList.add("open")</script>` + dashboardStyle

func TestBrowserPolicies(t *testing.T) {
	if os.Getenv("EVENER_HTML_VIEWER_BROWSER_TESTS") != "1" {
		t.Skip("opt-in Playwright engine checks")
	}
	var receiverHits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /source", func(w http.ResponseWriter, r *http.Request) { Write(w, []byte(counter)) })
	mux.HandleFunc("GET /receiver", func(w http.ResponseWriter, r *http.Request) {
		receiverHits.Add(1)
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("GET /receiver-hits", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, receiverHits.Load())
	})
	// The author document probes the hub receiver that the chat page reaches
	// through its benign control, so a working receiver and a denied child are
	// the same observation.
	probe := func(host string) []byte {
		return []byte(counter + fmt.Sprintf(`<script>fetch("http://%s/receiver").catch(() => {})</script>`, host))
	}
	mux.HandleFunc("GET /viewer", func(w http.ResponseWriter, r *http.Request) { Serve(w, r, probe(r.Host)) })
	// serveVariant keeps the production viewer response and applies one
	// test-only header change to it.
	serveVariant := func(w http.ResponseWriter, r *http.Request, edit func(http.Header)) {
		rec := httptest.NewRecorder()
		Serve(rec, r, probe(r.Host))
		maps.Copy(w.Header(), rec.Header())
		edit(w.Header())
		_, _ = w.Write(rec.Body.Bytes())
	}
	// These handlers keep the trusted viewer document but withhold the
	// production allowlist: absent, or present only as a report.
	withPolicy := func(reportOnly bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			serveVariant(w, r, func(header http.Header) {
				header.Del("Connection-Allowlist")
				if reportOnly {
					header.Set("Connection-Allowlist-Report-Only", "();report-to=evener-audit")
				}
			})
		}
	}
	mux.HandleFunc("GET /viewer-absent", withPolicy(false))
	mux.HandleFunc("GET /viewer-report-only", withPolicy(true))
	// The enforcing viewer with its high-entropy client hints withheld: the
	// boundary proof must not depend on version evidence.
	mux.HandleFunc("GET /viewer-withheld", func(w http.ResponseWriter, r *http.Request) {
		serveVariant(w, r, func(header http.Header) {
			header.Set("Permissions-Policy", header.Get("Permissions-Policy")+", ch-ua-high-entropy-values=()")
		})
	})
	mux.HandleFunc("GET /chat", func(w http.ResponseWriter, r *http.Request) {
		src := r.URL.Query().Get("viewer")
		if src == "" {
			src = "/viewer?viewer=1"
		}
		fmt.Fprintf(w, chatPage, src, chatControls)
	})
	for _, app := range []struct {
		path   string
		source []byte
	}{
		{"/app-flow", []byte(flowApp)},
		{"/app-viewport", []byte(viewportApp)},
		{"/app-tall", []byte(tallApp)},
		{"/app-fixed", []byte(fixedApp)},
		{"/app-loop", []byte(loopApp)},
		{"/app-reflow", []byte(reflowApp)},
		{"/app-image", []byte(imageApp)},
		{"/app-media", []byte(mediaApp)},
		{"/app-collapse", []byte(collapseApp)},
		{"/app-resize-loop", []byte(resizeLoopApp)},
		{"/app-ceiling-loop", []byte(ceilingApp)},
		{"/app-resize-ceiling", []byte(resizeCeilingApp)},
		{"/app-bands", []byte(bandsApp)},
		{"/app-insert-rule", []byte(insertRuleApp)},
		{"/app-collapse-request", []byte(collapseRequestApp)},
		{"/app-carried", []byte(carriedApp)},
		{"/app-ratchet", []byte(ratchetApp)},
		{"/app-ratio", []byte(ratioApp)},
		{"/app-ratio-fractional", []byte(fractionalRatioApp)},
		{"/app-stale-growth", []byte(staleGrowthApp)},
		{"/app-stale-grew", []byte(staleGrewApp)},
		{"/app-dashboard-grow", []byte(dashboardGrowApp)},
		{"/app-dashboard-shrink", []byte(dashboardShrinkApp)},
	} {
		mux.HandleFunc("GET "+app.path, func(w http.ResponseWriter, r *http.Request) { Serve(w, r, app.source) })
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	cmd := exec.CommandContext(t.Context(), "node", "../../frontend/scripts/check-html-viewer.mjs", server.URL)
	output, err := cmd.CombinedOutput()
	t.Logf("%s", output)
	if err != nil {
		t.Fatal(err)
	}
}

// TestViewerNegotiation keeps the authorized source as the default plain-text
// read and serves the viewer only for an explicit viewer request.
func TestViewerNegotiation(t *testing.T) {
	for _, tc := range []struct {
		path   string
		viewer bool
	}{
		{path: "/display"},
		{path: "/display?viewer=1", viewer: true},
	} {
		w := httptest.NewRecorder()
		Serve(w, httptest.NewRequest(http.MethodGet, tc.path, nil), []byte(counter))
		if inert := bytes.Equal(w.Body.Bytes(), []byte(counter)); inert == tc.viewer {
			t.Fatalf("%s served inert source = %v", tc.path, inert)
		}
		if contentType := w.Header().Get("Content-Type"); (contentType == "text/html; charset=utf-8") != tc.viewer {
			t.Fatalf("%s Content-Type = %q", tc.path, contentType)
		}
		if advertised := w.Header().Get("X-Evener-HTML-Interactive") == "1"; advertised == tc.viewer {
			t.Fatalf("%s interactive header = %q", tc.path, w.Header().Get("X-Evener-HTML-Interactive"))
		}
	}
}

func TestNativeWrapperRemainsInert(t *testing.T) {
	for _, path := range []string{"/display", "/display?viewer=1"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("User-Agent", "Mobile EvenerNative/1")
		w := httptest.NewRecorder()
		Serve(w, req, []byte(counter))
		if w.Body.String() != counter || w.Header().Get("X-Evener-HTML-Interactive") != "" || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Fatalf("native response was active: %s", path)
		}
	}
}
