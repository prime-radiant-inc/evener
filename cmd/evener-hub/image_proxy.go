package hub

import (
	"context"
	"net/http"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
)

// remoteSessionFileBudget bounds one proxied image or document read. The host
// reads a bounded amount from its own disk, so anything longer is a stalled
// channel, not a slow read; the request's own context still cancels earlier.
const remoteSessionFileBudget = 30 * time.Second

// remoteSessionImageFetcher is the source capability the two image routes use to
// serve a session that lives on another host. A source that cannot fetch (this
// hub's own local source, an unknown host, a source with no channel) is refused
// typed rather than read locally.
type remoteSessionImageFetcher interface {
	FetchSessionImage(ctx context.Context, params appwire.SessionImageParams) (appwire.SessionImageResponse, error)
}

// owningSourceAs resolves the source a host-qualified route id names to the
// capability T a proxied route calls. A missing registry, an unregistered
// source, and a source without T are one refusal: these routes can only be
// served from the owning host, never from a local read.
func owningSourceAs[T any](sources *appsource.Registry, ref appwire.Ref) (T, bool) {
	var none T
	source, err := sourceForThread(sources, ref.String(), "")
	if err != nil {
		return none, false
	}
	capability, ok := source.(T)
	return capability, ok
}

// proxyableSessionImage reports whether a host's answer is one of the shapes the
// local image routes serve: non-empty bytes within the image bound whose size
// and sha are the ones those bytes carry, and whose media type is the type those
// bytes themselves have. A host is contract-bound to all of them (see
// sessionImageFromHub), so a violation is refused rather than streamed — the
// proxy must not serve a size or a content type the local routes never do, nor
// bytes under a content-addressed URL or ETag they do not answer for. wantSHA is
// the sha the browser asked for (empty on the file-backed form).
func proxyableSessionImage(resp appwire.SessionImageResponse, wantSHA string) bool {
	if len(resp.Data) == 0 || int64(len(resp.Data)) > outputImageMaxBytes {
		return false
	}
	if resp.Size != int64(len(resp.Data)) {
		return false
	}
	sum := imageSha(resp.Data)
	if resp.SHA != sum || (wantSHA != "" && wantSHA != sum) {
		return false
	}
	mediaType, ok := supportedOutputImageMedia(resp.Data, "")
	return ok && mediaType == resp.MediaType
}

// hostQualifiedRouteRef reports whether a route id is the host-qualified form
// `s.id + ":" + <remote session id>` the outbound image translation writes for a
// remote session, and a remote session's thread ref has. A bare (legacy local)
// id and a "local:" id are not host-qualified and resolve against this hub's
// own state exactly as before.
func hostQualifiedRouteRef(id string) (appwire.Ref, bool) {
	ref, err := appwire.ParseRef(id)
	if err != nil || ref.SourceID == appwire.LocalSourceID {
		return appwire.Ref{}, false
	}
	return ref, true
}

// sessionImageProxyStatus maps one host AppWire failure onto the browser status
// the image proxy's contract pins: a malformed or refused request is a 400, an
// image that does not resolve is a 404, and an unattached/unknown host or a
// transport failure is a 503. Nothing falls back to a local read.
func sessionImageProxyStatus(err error) int {
	wire, ok := wireErrorFromError(err)
	if !ok {
		return http.StatusServiceUnavailable
	}
	if appwire.ErrorInfo(evenerErrorInfoFromData(wire.Data)) == appwire.ErrorResourceNotFound {
		return http.StatusNotFound
	}
	return statusForWireError(wire, http.StatusServiceUnavailable)
}

// serveRemoteSessionImage proxies one image request for a session that lives on
// another host: it resolves the owning source from the route id's source part,
// fetches the bytes through that host's attached-only client, and answers with
// the same shapes the local routes serve. A remote-stamped URL must never reach
// this hub's own filesystem resolution, so every failure here is a refusal —
// never a fall back to a local read.
func (s *WebServer) serveRemoteSessionImage(w http.ResponseWriter, r *http.Request, ref appwire.Ref, params appwire.SessionImageParams) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	fetcher, ok := owningSourceAs[remoteSessionImageFetcher](s.sources, ref)
	if !ok {
		http.Error(w, "remote host unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), remoteSessionFileBudget)
	defer cancel()
	resp, err := fetcher.FetchSessionImage(ctx, params)
	if err != nil {
		http.Error(w, "remote image unavailable", sessionImageProxyStatus(err))
		return
	}
	if !proxyableSessionImage(resp, params.SHA) {
		http.Error(w, "remote image unavailable", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", resp.MediaType)
	if params.SHA != "" {
		// Sha-addressed transcript content carries the same attachment and
		// nosniff headers as the local route.
		setTranscriptImageHeaders(w)
		// Sha-addressed content: safe to cache aggressively, exactly as the
		// local route answers.
		w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
		w.Header().Set("ETag", `"`+params.SHA+`"`)
	} else {
		w.Header().Set("Cache-Control", "private, max-age=60")
		w.Header().Set("ETag", `"`+resp.SHA+`"`)
	}
	if ifNoneMatchNames(r.Header.Get("If-None-Match"), w.Header().Get("ETag")) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(resp.Data)
}
