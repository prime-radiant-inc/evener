package htmlviewer

import (
	_ "embed"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"primeradiant.com/evener/envvars"
)

//go:embed envelope.js
var envelope string

const policy = "default-src 'none'; frame-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; font-src data:; media-src data:; connect-src 'none'; object-src 'none'; worker-src 'none'; form-action 'none'; base-uri 'none'"

// Serve negotiates only after the caller has authorized the immutable snapshot.
func Serve(w http.ResponseWriter, r *http.Request, source []byte) {
	if envvars.EVENERHTMLInteractive.Getenv() != "1" || slices.Contains(strings.Fields(r.UserAgent()), "EvenerNative/1") {
		Write(w, source)
		return
	}
	if r.URL.Query().Get("viewer") != "1" {
		w.Header().Set("X-Evener-HTML-Interactive", "1")
		Write(w, source)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", policy+"; frame-ancestors 'self'")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), display-capture=(), usb=(), serial=(), payment=()")
	// The author frame inherits this deny-all allowlist; the viewer proves the
	// inherited enforcement in its temporary child before mounting the snapshot.
	h.Set("Connection-Allowlist", "();report-to=evener-audit")
	// Only base64 snapshot bytes enter the trusted document. Its script decodes them
	// into the opaque iframe's srcdoc, never into the viewer's DOM as markup.
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><style>html,body,iframe{margin:0;width:100%%;height:100%%;border:0;display:block}</style><body data-source="%s" data-policy="%s"><script>%s</script>`, base64.StdEncoding.EncodeToString(source), policy, envelope)
}
