package htmlviewer

import (
	"bytes"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

func TestBrowserPolicies(t *testing.T) {
	if os.Getenv("EVENER_HTML_VIEWER_BROWSER_TESTS") != "1" {
		t.Skip("opt-in Playwright engine checks")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /source", func(w http.ResponseWriter, r *http.Request) { Write(w, []byte(counter)) })
	// This fixed app exercises local interaction, not a qualification to execute snapshots.
	const childPolicy = `default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'; worker-src 'none'; object-src 'none'; frame-src 'none'`
	mux.HandleFunc("GET /viewer", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", childPolicy+"; frame-ancestors 'self'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		fmt.Fprintf(w, `<!doctype html><style>html,body,iframe{margin:0;width:100%%;height:100%%;border:0;display:block}</style><iframe title="Counter" sandbox="allow-scripts" referrerpolicy="no-referrer" srcdoc="%s"></iframe>`, html.EscapeString(`<meta http-equiv="Content-Security-Policy" content="`+childPolicy+`">`+counter))
	})
	mux.HandleFunc("GET /chat", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><style>iframe{display:block;width:100%;height:100px;border:0}main.expanded iframe{height:80vh}</style><main><button onclick="this.parentElement.classList.toggle('expanded')">Expand</button><iframe title="Viewer" src="/viewer"></iframe></main>`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	cmd := exec.CommandContext(t.Context(), "node", "../../frontend/scripts/check-html-viewer.mjs", server.URL)
	output, err := cmd.CombinedOutput()
	t.Logf("%s", output)
	if err != nil {
		t.Fatal(err)
	}
}
