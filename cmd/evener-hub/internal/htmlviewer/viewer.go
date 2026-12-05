// Package htmlviewer writes the browser representation of an authorized HTML snapshot.
package htmlviewer

import "net/http"

// Write serves source, not an HTML document: no engine has qualified for active
// rendering. This also protects direct visits that have no enclosing iframe.
func Write(w http.ResponseWriter, source []byte) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-src 'none'; connect-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'; sandbox")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), display-capture=(), usb=(), serial=()")
	_, _ = w.Write(source)
}
