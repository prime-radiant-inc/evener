// Package vision selects the model and media for a tool-result description.
package vision

import (
	"context"
	"strings"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// Off is the canonical setting for disabling side-channel descriptions.
const Off = "off"

// Disabled matches only bare settings. A provider named off remains reachable
// as off/some-model.
func Disabled(setting string) bool {
	setting = strings.ToLower(strings.TrimSpace(setting))
	return setting == Off || setting == "none" || setting == "disabled"
}

type Route struct {
	Provider, Model string
	configured      bool
	disabled        bool
}

// Resolve binds a bare model to the active provider at call time. A malformed
// provider/model pair also falls back to a bare-model lookup.
func Resolve(profile *provider.Profile, setting string) Route {
	setting = strings.TrimSpace(setting)
	if setting == "" {
		return Route{Provider: profile.ID(), Model: profile.Model()}
	}
	if Disabled(setting) {
		return Route{disabled: true}
	}
	if prov, model, ok := strings.Cut(setting, "/"); ok && prov != "" && model != "" {
		return Route{Provider: prov, Model: model, configured: true}
	}
	return Route{Provider: profile.ID(), Model: setting, configured: true}
}

func (r Route) Ref() string { return r.Provider + "/" + r.Model }

func (r Route) isSession(profile *provider.Profile) bool {
	return r.Provider == profile.ID() && r.Model == profile.Model()
}

// Descriptions use a fixed low effort independent of the task. Adapters decide
// whether the level reaches the wire as a name, a toggle or a numeric budget.
const reasoningEffort = "low"

func sessionEffort(profile *provider.Profile) *string {
	if !profile.SupportsReasoning() {
		return nil
	}
	return new(llm.ClampReasoningEffort(reasoningEffort, profile.ReasoningEffortLevels()))
}

// Effort uses the active profile's own capabilities even when explicitly
// selected. An unresolved route gets no control it might reject.
func (r Route) Effort(profile *provider.Profile, client *llm.Client) *string {
	if r.isSession(profile) {
		return sessionEffort(profile)
	}
	res, err := client.Resolve(r.Ref())
	if err != nil || !res.Caps.ReasoningEnabled() {
		return nil
	}
	return new(llm.ClampReasoningEffort(reasoningEffort, res.Caps.EffortValues))
}

// Chat's file part is a gateway extension, so the row must explicitly vouch
// for PDF input. Let unresolved routes reach the provider for a diagnosis.
func (r Route) deliversDocument(profile *provider.Profile, client *llm.Client, doc *llm.DocumentData) bool {
	var res registry.Resolved
	if r.isSession(profile) {
		res = profile.Resolved()
	} else {
		var err error
		res, err = client.Resolve(r.Ref())
		if err != nil {
			return true
		}
	}
	return llm.DeliversUserMessageDocuments(res, doc) &&
		(res.Protocol != registry.ProtocolOpenAIChat || res.Caps.AcceptsModality("pdf"))
}

func SeesToolResultMedia(profile *provider.Profile, mediaType string, imageUnsupported bool) bool {
	return profile != nil && profile.SeesToolResultMedia(mediaType) && (!imageUnsupported || !llm.IsImageMediaType(mediaType))
}

// Snapshot pairs a route with the active profile and learned rejections from
// the same instant. A concurrent model change applies to the next description.
type Snapshot struct {
	Profile                 *provider.Profile
	Route                   Route
	ForRecovery             bool
	SessionImageUnsupported bool
	RouteImageUnsupported   bool
}

type Action uint8

const (
	Describe Action = iota
	Skip
	UnsupportedImage
	UndeliverableDocument
)

// Prepare skips a redundant native description only on the same registry.
// An explicit setting requests a description even if the model sees the bytes.
func (s Snapshot) Prepare(client *llm.Client, mediaType string, data []byte) (Route, llm.ContentPart, Action) {
	if s.Route.disabled {
		return Route{}, llm.ContentPart{}, Skip
	}
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if mt == "" {
		mt = "image/png"
	}
	if !s.Route.configured {
		if s.ForRecovery {
			return Route{}, llm.ContentPart{}, UnsupportedImage
		}
		if s.Profile.Registry() == client.Registry() && SeesToolResultMedia(s.Profile, mt, s.SessionImageUnsupported) {
			return Route{}, llm.ContentPart{}, Skip
		}
	}
	if llm.IsImageMediaType(mt) && s.RouteImageUnsupported {
		return Route{}, llm.ContentPart{}, UnsupportedImage
	}
	if !strings.HasPrefix(mt, "application/pdf") {
		part := llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{Data: data, MediaType: mt}}
		return s.Route, part, Describe
	}

	doc := &llm.DocumentData{Data: data, MediaType: mt, FileName: "document.pdf"}
	part := llm.ContentPart{Kind: llm.ContentDocument, Document: doc}
	if s.Route.deliversDocument(s.Profile, client, doc) {
		return s.Route, part, Describe
	}
	// Never ask a model to describe a document its adapter would omit.
	if s.Profile.AcceptsDocumentInput(doc) {
		return Resolve(s.Profile, ""), part, Describe
	}
	return Route{}, llm.ContentPart{}, UndeliverableDocument
}

// RetrySession permits one attempt on the active model with its own effort
// ladder. A provider reroute or refusal fallback may already have run it.
func (s Snapshot) RetrySession(ctx context.Context, part llm.ContentPart, err error, ranSessionModel bool) (*string, bool) {
	if err == nil || ranSessionModel || ctx.Err() != nil {
		return nil, false
	}
	switch part.Kind {
	case llm.ContentImage:
		if !s.Profile.AcceptsImageInput() || s.ForRecovery || s.SessionImageUnsupported {
			return nil, false
		}
	case llm.ContentDocument:
		if !s.Profile.AcceptsDocumentInput(part.Document) {
			return nil, false
		}
	default:
		return nil, false
	}
	return sessionEffort(s.Profile), true
}
