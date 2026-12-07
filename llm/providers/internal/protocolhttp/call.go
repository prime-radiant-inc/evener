// Package protocolhttp is the HTTP plumbing shared by the protocol packages:
// it turns a built body and a Resolved record into a wire request in the
// spec §8.2 order (prune, body constants, authenticator, request preparer),
// executes it with API-attempt logging, and classifies failures. Protocol
// packages own only the body shape and the response decoding.
package protocolhttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/transport"
	"primeradiant.com/evener/llm/registry"
)

// DefaultClient serves protocols whose Client is nil.
var DefaultClient = &http.Client{}

// Call describes one HTTP exchange for a Resolved record.
type Call struct {
	// Operation labels the call in failure messages, e.g. "messages.create".
	Operation string
	// EndpointFamily is the apilog endpoint_family, e.g. "anthropic_messages".
	EndpointFamily string
	Method         string
	URL            string
	// Body is the built body; nil for GET. Prepare mutates it in place —
	// the prune deletes the fields the row turns off, the transport's body
	// constants are written into it, and a RequestPreparer may rename or
	// drop keys — so callers must not reuse a Body across calls or read it
	// back expecting the shape their builder produced.
	Body map[string]any
	// Headers are the protocol's fixed headers (anthropic-version, session
	// affinity); they are set after res.Headers so the protocol wins.
	Headers map[string]string
	Req     llm.Request
	Res     registry.Resolved
	// Client is nil for DefaultClient.
	Client *http.Client
	// Reclassify, when set, post-processes the classified error of a non-2xx
	// response (google's gRPC status remap); it receives the body and the
	// error ClassifyHTTPError produced.
	Reclassify func(status int, body []byte, err error) error
	// FinalizeBody, when set, runs after transport constants and the request
	// preparer, immediately before the final body is marshaled. Its context
	// carries the active attempt's deadline and cancellation.
	FinalizeBody func(ctx context.Context, body map[string]any) error
	// ForbidTools rejects the request before HTTP send if the wire body
	// contains non-empty tool definitions, tool-choice controls, or native
	// search fields after pruning, body constants, and finalization.
	ForbidTools bool
}

// Prepared is a Call after prune → constants → auth → prepare.
type Prepared struct {
	Request      *http.Request
	Body         []byte
	PrunedFields []string
	material     llm.APILogCredentialMaterial
}

// Prepare assembles the wire request without sending it (spec §8.2 steps
// 2–4): prune by Fields, apply Transport.Body constants, set the layered
// headers, run the authenticator, then the request preparer, and marshal
// the final body. Steps 2–4 all edit c.Body in place, so c.Body is the
// wire body afterwards, not the body the protocol built.
func Prepare(ctx context.Context, c *Call) (*Prepared, error) {
	forbidTools := c.ForbidTools || c.Req.RequireNoTools
	var pruned []string
	if c.Body != nil {
		pruned = registry.Prune(c.Body, c.Res.Caps, c.Res.Protocol)
		registry.ApplyBodyConstants(c.Body, c.Res.Transport.Body)
		if forbidTools {
			if err := checkNoToolsInBody(c.Body, c.Res.Instance); err != nil {
				return nil, err
			}
		}
	}
	httpReq, err := http.NewRequestWithContext(ctx, c.Method, c.URL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range c.Res.Headers {
		httpReq.Header.Set(k, v)
	}
	for k, v := range c.Res.CredentialHeaders {
		httpReq.Header.Set(k, v)
	}
	for k, v := range c.Headers {
		httpReq.Header.Set(k, v)
	}
	if c.Body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	auth := llm.AuthenticatorForContext(ctx, c.Res.Transport.Auth)
	if auth == nil {
		return nil, &llm.ConfigurationError{Message: fmt.Sprintf("instance %q: no authenticator for auth scheme %q", c.Res.Instance, c.Res.Transport.Auth)}
	}
	if err := auth.Apply(ctx, httpReq, c.Res); err != nil {
		return nil, err
	}
	bodyMutatedAfterCheck := false
	if preparer, ok := auth.(llm.RequestPreparer); ok && c.Body != nil {
		if err := preparer.PrepareRequest(ctx, httpReq, c.Body, c.Req, c.Res); err != nil {
			return nil, err
		}
		bodyMutatedAfterCheck = true
	}
	if c.FinalizeBody != nil && c.Body != nil {
		if err := c.FinalizeBody(ctx, c.Body); err != nil {
			return nil, err
		}
		bodyMutatedAfterCheck = true
	}
	if forbidTools && bodyMutatedAfterCheck && c.Body != nil {
		if err := checkNoToolsInBody(c.Body, c.Res.Instance); err != nil {
			return nil, err
		}
	}
	p := &Prepared{Request: httpReq, PrunedFields: pruned}
	if c.Body != nil {
		b, err := MarshalBody(c.Body)
		if err != nil {
			return nil, err
		}
		p.Body = b
		httpReq.Body = io.NopCloser(bytes.NewReader(b))
		httpReq.ContentLength = int64(len(b))
		httpReq.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
	}
	p.material = credentialMaterial(c.Res, httpReq)
	return p, nil
}

var (
	forbiddenToolKeys       = []string{"tools", "tool_choice", "tool_config", "toolConfig", "functions", "function_call"}
	forbiddenSearchKeys     = []string{"web_search_options", "google_search"}
	forbiddenGenCfgToolKeys = []string{"tools", "tool_choice", "tool_config", "toolConfig"}
)

func checkNoToolsInBody(body map[string]any, instance string) error {
	for _, k := range forbiddenToolKeys {
		if v, exists := body[k]; exists && isActiveWireField(v, false) {
			return forbidToolsError(instance, k)
		}
	}
	for _, k := range forbiddenSearchKeys {
		if v, exists := body[k]; exists && isActiveWireField(v, true) {
			return forbidToolsError(instance, k)
		}
	}
	if genCfg, ok := body["generation_config"].(map[string]any); ok {
		for _, k := range forbiddenGenCfgToolKeys {
			if v, exists := genCfg[k]; exists && isActiveWireField(v, false) {
				return forbidToolsError(instance, "generation_config."+k)
			}
		}
		if v, exists := genCfg["google_search"]; exists && isActiveWireField(v, true) {
			return forbidToolsError(instance, "generation_config.google_search")
		}
	}
	switch inputItems := body["input"].(type) {
	case []any:
		for _, item := range inputItems {
			m, ok := item.(map[string]any)
			if ok && m["type"] == "additional_tools" && isActiveWireField(m["tools"], false) {
				return forbidToolsError(instance, "input.additional_tools.tools")
			}
		}
	case []map[string]any:
		for _, m := range inputItems {
			if m["type"] == "additional_tools" && isActiveWireField(m["tools"], false) {
				return forbidToolsError(instance, "input.additional_tools.tools")
			}
		}
	}
	return nil
}

func forbidToolsError(instance, field string) error {
	return &llm.ConfigurationError{
		ProviderInstance: instance,
		Message:          fmt.Sprintf("request forbids tools, but wire body carries %q", field),
	}
}

// isActiveWireField reports whether v carries an active tool or search field.
// When emptyObjectActive is true (native search keys like web_search_options
// and google_search), an empty object ({}) counts as active because both APIs
// enable default search for {}.
func isActiveWireField(v any, emptyObjectActive bool) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) != ""
	case bool:
		return x
	case json.RawMessage:
		trimmed := bytes.TrimSpace(x)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("false")) || bytes.Equal(trimmed, []byte(`""`)) {
			return false
		}
		if !emptyObjectActive && (bytes.Equal(trimmed, []byte("[]")) || bytes.Equal(trimmed, []byte("{}"))) {
			return false
		}
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer:
		if rv.IsNil() {
			return false
		}
		return isActiveWireField(rv.Elem().Interface(), emptyObjectActive)
	case reflect.Map:
		if rv.IsNil() {
			return false
		}
		return emptyObjectActive || rv.Len() > 0
	case reflect.Slice, reflect.Array:
		return rv.Len() > 0
	default:
		return true
	}
}

// URL joins the resolved base URL with an endpoint template, substituting
// {model} with the URL-escaped wire id (spec §9.1). Callers check for
// registry.EndpointUnsupported first.
func URL(res registry.Resolved, template string) string {
	path := strings.ReplaceAll(template, "{model}", url.PathEscape(res.WireID))
	return strings.TrimRight(res.Transport.BaseURL, "/") + path
}

// ModelInBody reports whether the completion path lacks {model}, in which
// case the body carries the wire id (spec §9.1).
func ModelInBody(res registry.Resolved) bool {
	return !strings.Contains(res.Transport.Endpoint, "{model}")
}

// authHeaderName is the header the scheme writes the credential to.
func authHeaderName(res registry.Resolved) string {
	if res.Transport.Auth == registry.AuthHeader && res.Transport.AuthHeader != "" {
		return res.Transport.AuthHeader
	}
	return "Authorization"
}

// credentialMaterial names every header that carries a credential and
// every value that must never reach a log: the resolved credential, the
// credential headers, the value the authenticator wrote (a Codex or ADC
// bearer token is not res.Credential.Value), and any userinfo the base URL
// carries.
func credentialMaterial(res registry.Resolved, httpReq *http.Request) llm.APILogCredentialMaterial {
	header := authHeaderName(res)
	names := []string{header}
	values := []string{res.Credential.Value}
	if httpReq != nil {
		if v := httpReq.Header.Get(header); v != "" {
			values = append(values, v, strings.TrimPrefix(v, "Bearer "))
		}
	}
	for name, value := range res.CredentialHeaders {
		names = append(names, name)
		values = append(values, value)
	}
	if httpReq != nil && httpReq.URL != nil && httpReq.URL.User != nil {
		values = append(values, httpReq.URL.User.Username())
		if password, ok := httpReq.URL.User.Password(); ok {
			values = append(values, password)
		}
	}
	return llm.NewAPILogCredentialMaterial(names, nil, values...)
}

func (c *Call) httpClient() *http.Client {
	var client *http.Client
	if c.Client != nil {
		client = c.Client
	} else {
		client = DefaultClient
	}
	clientCopy := *client
	checkRedirect := client.CheckRedirect
	credentialHeaders := make([]string, 0, len(c.Res.CredentialHeaders)+1)
	if c.Res.Transport.AuthHeader != "" {
		credentialHeaders = append(credentialHeaders, c.Res.Transport.AuthHeader)
	}
	for name := range c.Res.CredentialHeaders {
		credentialHeaders = append(credentialHeaders, name)
	}
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if checkRedirect != nil {
			if err := checkRedirect(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 && via[0].URL != nil && req.URL != nil && via[0].URL.Host != req.URL.Host {
			for _, name := range credentialHeaders {
				req.Header.Del(name)
			}
		}
		return nil
	}
	return &clientCopy
}

func (c *Call) metaBuilder(p *Prepared) transport.APIAttemptMetaBuilder {
	return func(wireRequest *http.Request, requestBody []byte) llm.APIAttemptMeta {
		return llm.APIAttemptMeta{
			ProviderInstance:   c.Res.Instance,
			RequestModel:       c.Req.Model,
			HistoryMode:        c.Req.HistoryMode,
			EndpointFamily:     c.EndpointFamily,
			Protocol:           c.Res.Protocol,
			RequestBody:        requestBody,
			PrunedFields:       p.PrunedFields,
			CredentialMaterial: credentialMaterial(c.Res, wireRequest),
		}
	}
}

// classify turns a non-2xx response into the typed error, applying the
// call's Reclassify hook when present.
func (c *Call) classify(status int, headers http.Header, body []byte) error {
	err := llm.ClassifyHTTPError(c.Operation, status, headers, body, c.Res)
	if c.Reclassify != nil {
		err = c.Reclassify(status, body, err)
	}
	return err
}
