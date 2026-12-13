package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestHTMLInspectionBrowser(t *testing.T) {
	if os.Getenv("EVENER_HTML_VIEWER_BROWSER_TESTS") != "1" {
		t.Skip("requires local Playwright browser")
	}
	t.Setenv("EVENER_HTML_INTERACTIVE", "1")
	fixture, dir, session := docServeTestServer(t)
	cfg := fixture.cfg
	cfg.AuthToken = "html-browser-fixture"
	web := NewWebServer(cfg)
	root := sessionStateDir(t.Context(), cfg, session)
	const path = "counter.html"
	const src = `<!doctype html><button>0</button><script>let n=0;document.querySelector('button').onclick=e=>e.target.textContent=++n</script>`
	if err := os.WriteFile(filepath.Join(dir, path), []byte(src), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := htmlapps.Publish(t.Context(), root, session, "counter", path, func(p string) (*os.File, error) { return os.Open(filepath.Join(dir, p)) })
	if err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(schema.SessionTranscriptPath(root, session), transcript.Header{SessionID: session})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	turn := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "display_html", ToolCallID: "counter", ToolState: raw}}}})
	if _, err = w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	mux := http.NewServeMux()
	mux.Handle("/", web.Handler())
	mux.HandleFunc("POST /fixture/inspect", func(w http.ResponseWriter, r *http.Request) {
		// A request starting in Playwright does not mean the authenticated handler has registered it yet.
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			web.htmlDebug.mu.Lock()
			ready := len(web.htmlDebug.waiters) > 0
			web.htmlDebug.mu.Unlock()
			if ready {
				break
			}
			select {
			case <-ctx.Done():
				http.Error(w, "no attached browser", 503)
				return
			case <-tick.C:
			}
		}
		p := appwire.HTMLDebugRequest{CallID: strconv.FormatInt(calls.Add(1), 10), SnapshotRef: d.SnapshotRef, Javascript: `const b=await debug.waitFor(()=>document.querySelector('button')); const before=b.textContent; b.click(); return {before,after:b.textContent,width:innerWidth}`, Viewport: appwire.HTMLDebugViewport{Width: 390, Height: 844}, DeadlineMS: time.Now().Add(8 * time.Second).UnixMilli()}
		result := web.htmlDebug.run(ctx, session, "fixture-instance", p)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "frontend/scripts/check-html-inspection.mjs", server.URL, "local:"+session, d.DisplayID)
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}
