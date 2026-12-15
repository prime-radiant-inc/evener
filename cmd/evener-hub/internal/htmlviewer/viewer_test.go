package htmlviewer

import (
	"bytes"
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
const chatPage = `<!doctype html><style>iframe{display:block;width:100%%;height:min(var(--snapshot-height,100px),200dvh);border:0}main.expanded iframe{height:80vh}</style><main><button onclick="this.parentElement.classList.toggle('expanded')">Expand</button><div style="overflow-y:auto;block-size:100vh"><div id="seat"><div><iframe title="Viewer" src="%s"></iframe></div></div></div></main><button id="control" onclick="fetch('/receiver').then(() => this.dataset.control = 'ok')">Control</button>`

// The sizing apps give the live frame a deterministic extent, so the browser
// check can assert the frame follows author content instead of its caps.
const flowApp = `<style>body{margin:20px}button{display:block;height:30px;margin:0}#flow{height:250px;margin:0}#tall{margin:0}</style>` +
	counter +
	`<div id="flow"></div>` +
	`<button id="toggle" onclick="var t=document.getElementById('tall');if(t)t.remove();else{t=document.createElement('div');t.id='tall';t.style.height='600px';document.body.appendChild(t)}">toggle</button>` +
	`<button id="noise" onclick="parent.postMessage('noise','*');parent.postMessage(7,'*');parent.postMessage({type:'snapshot-size',height:1e9},'*');parent.postMessage({type:'snapshot-size',height:-4},'*');parent.postMessage({type:'snapshot-size',height:'900'},'*')">noise</button>`

const viewportApp = `<style>html,body{margin:0;height:100%}#game{height:100%}</style>` + counter + `<div id="game"></div>`

const tallApp = `<style>html,body{margin:0}#long{height:3000px;margin:0}</style>` + counter + `<div id="long"></div>`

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
		fmt.Fprintf(w, chatPage, src)
	})
	for _, app := range []struct {
		path   string
		source []byte
	}{
		{"/app-flow", []byte(flowApp)},
		{"/app-viewport", []byte(viewportApp)},
		{"/app-tall", []byte(tallApp)},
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
