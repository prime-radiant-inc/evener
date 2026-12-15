package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// dockview-core 7.0.2 opens its default same-origin URL /popout.html in
// window.open, waits for that document's `load` event, then appends the
// popped-out group into document.body and clones the opener's stylesheets in
// (popoutWindow.js:82 url, :83 same-origin assert, :128 load, :135 body
// append, :136 addStyles; dom.js:135 addStyles). The hub must serve a minimal
// same-origin HTML document there: a valid page with a <body> to append into,
// and nothing that would boot a second copy of the app.
func TestWeb_PopoutShell_ServesMinimalSameOriginDocument(t *testing.T) {
	s := newTestWebServer(t)
	rr := authedGet(t, s, "/popout.html")

	if rr.Code != http.StatusOK {
		t.Fatalf("GET /popout.html: code=%d body=%q", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type=%q, want text/html; charset=utf-8", ct)
	}
	body := rr.Body.String()
	// dockview appends the popped group into document.body on load, so a body
	// element must exist.
	if !strings.Contains(body, "<body") {
		t.Fatalf("shell needs a <body> for dockview to append into: %q", body)
	}
	// The only content the evidence demands: a charset and a title. dockview
	// overwrites the title with the opener's at load time, but the served
	// document still declares its own identity.
	if !strings.Contains(body, `<meta charset="utf-8">`) {
		t.Fatalf("shell must declare charset utf-8: %q", body)
	}
	if !strings.Contains(body, "<title>evener</title>") {
		t.Fatalf("shell must title itself evener: %q", body)
	}
	// It must NOT boot the SPA: dockview clones the opener's stylesheets into
	// the popout, so the shell needs no CSS or JS of its own, and booting a
	// second app instance here is exactly the failure the served shell exists
	// to prevent (a bare SPA fallback would return index.html and do just that).
	if strings.Contains(body, `id="root"`) {
		t.Fatalf("popout shell must not mount the SPA root: %q", body)
	}
	if strings.Contains(body, "webassets") || strings.Contains(body, "<script") {
		t.Fatalf("popout shell must be inert (no app assets or scripts): %q", body)
	}
}

// The popout shell is public and inert: an empty static document with no
// scripts, styles, or data, so it carries no credential and exposes nothing.
// Data routes stay behind the capability credential.
func TestWeb_PopoutShell_PublicInertDocument(t *testing.T) {
	const token = "test-token-popout"
	s := NewWebServer(hubcore.WebConfig{AuthToken: token, Past: hubcore.NewPastIndex("")})

	anon := httptest.NewRequest(http.MethodGet, "/popout.html", nil)
	anonRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(anonRec, anon)
	if anonRec.Code != http.StatusOK {
		t.Fatalf("anonymous /popout.html: code=%d body=%q", anonRec.Code, anonRec.Body.String())
	}
	assertInertPopoutDocument(t, anonRec.Body.String())

	authed := httptest.NewRequest(http.MethodGet, "/popout.html", nil)
	authed.Header.Set("Authorization", "Bearer "+token)
	authedRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(authedRec, authed)
	if authedRec.Code != http.StatusOK {
		t.Fatalf("authed /popout.html: code=%d body=%q", authedRec.Code, authedRec.Body.String())
	}
	assertInertPopoutDocument(t, authedRec.Body.String())

	protected := httptest.NewRequest(http.MethodGet, "/api/debug/subscriptions", nil)
	protectedRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(protectedRec, protected)
	if protectedRec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous protected route: code=%d, want 401", protectedRec.Code)
	}
}

// assertInertPopoutDocument parses the served body and proves its structure
// independently of the production constant: only the empty document skeleton
// may exist, non-whitespace text is confined to the title, and attributes are
// limited to lang on <html> and charset on <meta>.
func assertInertPopoutDocument(t *testing.T, body string) {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parse popout shell: %v", err)
	}
	var elements []string
	var bodyNode *html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.DocumentNode:
		case html.DoctypeNode:
			if n.Data != "html" {
				t.Fatalf("unexpected doctype %q", n.Data)
			}
		case html.ElementNode:
			elements = append(elements, n.Data)
			if n.Data == "body" {
				bodyNode = n
			}
			for _, attr := range n.Attr {
				switch n.Data {
				case "html":
					if attr.Key != "lang" {
						t.Fatalf("unexpected <html> attribute %q", attr.Key)
					}
				case "meta":
					if attr.Key != "charset" {
						t.Fatalf("unexpected <meta> attribute %q", attr.Key)
					}
				default:
					t.Fatalf("unexpected attribute %q on <%s>", attr.Key, n.Data)
				}
			}
		case html.TextNode:
			if strings.TrimSpace(n.Data) == "" {
				break
			}
			if n.Parent == nil || n.Parent.Type != html.ElementNode || n.Parent.Data != "title" {
				t.Fatalf("unexpected text outside <title>: %q", n.Data)
			}
		default:
			t.Fatalf("unexpected node type %v in popout shell", n.Type)
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	if got, want := strings.Join(elements, ","), "html,head,meta,title,body"; got != want {
		t.Fatalf("popout shell elements = %q, want %q", got, want)
	}
	if bodyNode == nil {
		t.Fatal("popout shell has no body")
	}
	if bodyNode.FirstChild != nil {
		t.Fatal("popout shell body is not empty")
	}
}
