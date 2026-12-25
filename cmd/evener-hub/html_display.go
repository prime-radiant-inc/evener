package hub

import (
	"context"
	"net/http"

	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/htmlviewer"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

func localHTMLDisplay(ctx context.Context, cfg hubcore.WebConfig, p appwire.HTMLDisplayReadParams) (appwire.HTMLDisplayReadResponse, error) {
	var zero appwire.HTMLDisplayReadResponse
	if identifier.ValidateSessionID(p.SessionID) != nil {
		return zero, appwire.InvalidParams("invalid local session")
	}
	root := sessionStateDir(ctx, cfg, p.SessionID)
	if root == "" {
		if entry, ok := derivedEntryForFollowUp(ctx, cfg, appwire.ThreadReadParams{ThreadID: p.SessionID}); ok {
			root = entry.StateDir
		}
	}
	if root == "" {
		return zero, appwire.ResourceNotFound("session unavailable")
	}
	d, source, err := htmlapps.ReadRecorded(ctx, root, p.SessionID, p.DisplayID)
	if err != nil {
		return zero, appwire.ResourceNotFound("display unavailable")
	}
	return appwire.HTMLDisplayReadResponse{DisplayID: d.DisplayID, Data: source}, nil
}

type remoteHTMLDisplayReader interface {
	FetchHTMLDisplay(context.Context, appwire.HTMLDisplayReadParams) (appwire.HTMLDisplayReadResponse, error)
}

func (s *WebServer) handleHTMLDisplay(w http.ResponseWriter, r *http.Request) {
	session := canonicalRouteID(r.PathValue("session"))
	p := appwire.HTMLDisplayReadParams{SessionID: session, DisplayID: r.PathValue("display")}
	var result appwire.HTMLDisplayReadResponse
	var err error
	if ref, remote := hostQualifiedRouteRef(session); remote {
		owner, ok := owningSourceAs[remoteHTMLDisplayReader](s.sources, ref)
		if !ok {
			http.Error(w, "owner unavailable", http.StatusServiceUnavailable)
			return
		}
		p.SessionID = ref.ThreadID
		ctx, cancel := context.WithTimeout(r.Context(), remoteSessionFileBudget)
		defer cancel()
		result, err = owner.FetchHTMLDisplay(ctx, p)
	} else {
		result, err = localHTMLDisplay(r.Context(), s.cfg, p)
	}
	if err != nil {
		http.Error(w, "display unavailable", sessionDocumentProxyStatus(err))
		return
	}
	if result.DisplayID != p.DisplayID || len(result.Data) > htmlapps.MaxBytes {
		http.Error(w, "invalid owner response", http.StatusBadGateway)
		return
	}
	htmlviewer.Serve(w, r, result.Data)
}
