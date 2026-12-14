package responses

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/protocolhttp"
	"primeradiant.com/evener/llm/providers/internal/requestutil"
	"primeradiant.com/evener/llm/registry"
)

// openAIRow keeps only advertised facts for a data[] row (registry.Model
// carries no field the row doesn't report): the limit chains the union row
// shares with every route, the listed reasoning facts, and a gateway's own
// per-model facts.
func openAIRow(m requestutil.ModelListEntry) registry.Model {
	caps := registry.Caps{}
	m.ApplyLimitCaps(&caps)
	// A gateway row's listed reasoning facts fill the capability, ladder and
	// default a bare OpenAI listing never states: without them an
	// uncatalogued gateway model resolves with no ladder and no default.
	requestutil.ApplyListedReasoningFacts(&caps, m.Reasoning, m.SupportedReasoningLevels, m.DefaultReasoningLevel)
	// A gateway's own per-model facts (lunaroute's shape) fill the tool
	// verdict and wire dialect.
	requestutil.ApplyGatewayFacts(&caps, m.Architecture, m.Capabilities.GatewayCapabilities, m.ClientCompat)
	return registry.Model{ID: m.ID, Caps: caps}
}

// codexRowID returns the row's identifier: the Codex backend reports it
// under any of three keys, in this order of preference.
func codexRowID(m requestutil.ModelListEntry) string {
	for _, candidate := range []string{m.Slug, m.ID, m.Model} {
		if strings.TrimSpace(candidate) != "" {
			return candidate
		}
	}
	return ""
}

// codexRow keeps only advertised facts for a models[] row: the limit chains
// the union row shares with every route, the listed reasoning facts, and
// the modalities the backend states per model.
func codexRow(m requestutil.ModelListEntry) registry.Model {
	caps := registry.Caps{}
	m.ApplyLimitCaps(&caps)
	// The Codex backend's own rows state no reasoning object; one that does
	// publish the fact is read like any other row's. Its rows carry the
	// ladder and, alone among listings, the effort a model runs at when
	// the request omits one (spec §7.4).
	requestutil.ApplyListedReasoningFacts(&caps, m.Reasoning, m.SupportedReasoningLevels, m.DefaultReasoningLevel)
	caps.InputModalities = requestutil.DedupStrings(m.InputModalities)
	return registry.Model{ID: codexRowID(m), Caps: caps}
}

// ListModels implements llm.Protocol. The platform API answers with data[]
// and the Codex backend with models[]; both map to registry rows carrying
// only the facts they advertise.
func (p *Protocol) ListModels(ctx context.Context, res registry.Resolved) ([]registry.Model, error) {
	if res.Transport.ModelsEndpoint == registry.EndpointUnsupported {
		return nil, llm.ErrModelListingUnsupported
	}
	modelsEndpoint := res.Transport.ModelsEndpoint
	if res.Transport.Auth == registry.AuthOAuthOpenAICodex {
		var err error
		modelsEndpoint, err = requestutil.WithQuery(modelsEndpoint, "client_version", res.Transport.CodexClientVersion)
		if err != nil {
			return nil, fmt.Errorf("models.list: %w", err)
		}
	}
	call := &protocolhttp.Call{Operation: "models.list", EndpointFamily: "openai_models", Method: http.MethodGet, URL: protocolhttp.URL(res, modelsEndpoint), Req: llm.Request{Model: "*", AdapterTimeout: llm.ModelListingTimeout(ctx)}, Res: res, Client: p.Client}
	var rows []registry.Model
	err := protocolhttp.Do(ctx, call, func(r *protocolhttp.Result) (*llm.Response, error) {
		var payload struct {
			Data   []json.RawMessage `json:"data"`
			Models []json.RawMessage `json:"models"`
		}
		if err := json.Unmarshal(r.Body, &payload); err != nil {
			return nil, fmt.Errorf("models.list: %w", err)
		}
		// Rows decode independently; the guard below fails only a listing
		// with no usable row, wrapping the row's own decode error.
		openAIRows, dataErr := requestutil.DecodeListingRows[requestutil.ModelListEntry](payload.Data)
		codexRows, modelsErr := requestutil.DecodeListingRows[requestutil.ModelListEntry](payload.Models)
		for _, e := range openAIRows {
			if registry.IsChatModelID(e.ID) {
				rows = append(rows, openAIRow(e))
			}
		}
		for _, e := range codexRows {
			if id := codexRowID(e); registry.IsChatModelID(id) {
				rows = append(rows, codexRow(e))
			}
		}
		rowErr := dataErr
		if rowErr == nil {
			rowErr = modelsErr
		}
		if rowErr != nil && len(rows) == 0 {
			return nil, fmt.Errorf("models.list: %w", rowErr)
		}
		slices.SortFunc(rows, func(a, b registry.Model) int { return cmp.Compare(a.ID, b.ID) })
		return nil, nil
	})
	return rows, err
}
