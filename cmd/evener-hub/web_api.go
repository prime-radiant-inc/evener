package hub

import (
	"encoding/json"
	"errors"
	"net/http"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/internal/endpointidentity"
)

func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, msg string) {
	writeAPIJSON(w, status, hubapi.ErrorResponse{Error: msg})
}

func writeAPIWireError(w http.ResponseWriter, fallbackStatus int, err error) {
	wire, ok := wireErrorFromError(err)
	if !ok {
		writeAPIError(w, fallbackStatus, err.Error())
		return
	}
	writeAPIJSON(w, statusForWireError(wire, fallbackStatus), hubapi.ErrorResponse{
		Error:           wire.Message,
		Code:            wire.Code,
		EvenerErrorInfo: evenerErrorInfoFromData(wire.Data),
	})
}

func wireErrorFromError(err error) (appwire.WireError, bool) {
	if wire, ok := errors.AsType[appwire.WireError](err); ok {
		return wire, true
	}
	return appwire.WireError{}, false
}

func statusForWireError(wire appwire.WireError, fallback int) int {
	switch wire.Code {
	case appwire.CodeInvalidParams, appwire.CodeInvalidRequest:
		return http.StatusBadRequest
	case appwire.CodeMethodNotFound:
		return http.StatusNotFound
	case appwire.CodeConflict:
		return http.StatusConflict
	case appwire.CodeUnavailable:
		return http.StatusServiceUnavailable
	case appwire.CodeInternalError:
		return http.StatusInternalServerError
	default:
		return fallback
	}
}

func evenerErrorInfoFromData(data any) string {
	decoded, _ := appwire.DecodedErrorData(data)
	return string(decoded.EvenerErrorInfo)
}

// clientMutationIDFromData reads the clientMutationId out of a WireError's
// Data, in whichever shape the wire client decoded it. Callers decide what an
// empty id means.
func clientMutationIDFromData(data any) string {
	decoded, _ := appwire.DecodedErrorData(data)
	return decoded.ClientMutationID
}

// healthResponseWithProof adds the token-possession proof without changing
// the shared client HealthResponse contract: only a caller that offered a
// nonce receives it.
type healthResponseWithProof struct {
	hubapi.HealthResponse
	IdentityProof string `json:"identity_proof,omitempty"`
}

func (s *WebServer) handleAPIHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	// The hub self-update poll watches this endpoint for the version the new
	// binary reports, so a cached answer would hide the restart.
	w.Header().Set("Cache-Control", "no-store")
	nonce := r.URL.Query().Get(endpointidentity.NonceParam)
	writeAPIJSON(w, http.StatusOK, healthResponseWithProof{
		HealthResponse: hubapi.HealthResponse{
			Version:          buildinfo.Version(),
			BootID:           s.cfg.HubBootID,
			MobileAPIVersion: hubapi.MobileAPIVersion,
			StartedAt:        s.startedAt,
			HubAddr:          s.cfg.HubAddr,
			RunDir:           s.cfg.RunDir,
			StateGlob:        s.apiStateGlob(),
			BackendGitSha:    buildinfo.GitSHA,
			FrontendHash:     s.frontendHash,
			WebAppBuilt:      webAppBuilt(distFS()),
			Capabilities: hubapi.HealthCapabilities{
				TranscriptFollow: true,
				Fork:             true,
			},
		},
		IdentityProof: endpointidentity.Proof(s.cfg.AuthToken, endpointidentity.HubHealthDomain, nonce),
	})
}

func (s *WebServer) handleAPIDebugSubscriptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeAPIJSON(w, http.StatusOK, s.appRPC.DebugSubscriptions())
}

func (s *WebServer) apiStateGlob() string {
	if s.cfg.Past == nil {
		return ""
	}
	return s.cfg.Past.StateGlob()
}
