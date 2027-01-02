package hosts

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm/registry"
)

// CredentialsPusher serves evener/host/pushCredentials: it copies the
// controller's local provider-instance keys to one named remote host. It shares
// the host registry and the per-host client seam with AdminController.
type CredentialsPusher struct {
	admin    *AdminController
	creds    *credentials.Store
	credsErr error
}

// NewCredentialsPusher constructs a CredentialsPusher.
func NewCredentialsPusher(admin *AdminController, creds *credentials.Store, credsErr error) *CredentialsPusher {
	return &CredentialsPusher{admin: admin, creds: creds, credsErr: credsErr}
}

// Push copies every local credentials-store entry to params.Host's own store and
// reports one result per entry.
func (p *CredentialsPusher) Push(ctx context.Context, params appwire.HostPushCredentialsParams) (appwire.HostPushCredentialsResponse, error) {
	host := strings.TrimSpace(params.Host)
	if _, ok := p.admin.hosts.Get(host); !ok {
		return appwire.HostPushCredentialsResponse{}, appwire.InvalidParams(fmt.Sprintf("unknown host %q", host))
	}
	remote, err := p.admin.RemoteSourceFor(host)
	if err != nil {
		return appwire.HostPushCredentialsResponse{}, err
	}
	if p.creds == nil {
		reason := "credential push requires a local credentials store"
		if p.credsErr != nil {
			reason = "credential push requires a local credentials store, and this hub's could not be read: " + p.credsErr.Error()
		}
		return appwire.HostPushCredentialsResponse{}, appwire.InternalError(reason)
	}

	names := p.creds.Names()
	slices.Sort(names)

	var listRaw json.RawMessage
	if err := p.forward(ctx, remote, appwire.MethodEvenerInstanceList, appwire.EmptyParams{}, &listRaw); err != nil {
		return appwire.HostPushCredentialsResponse{}, err
	}
	var listing appwire.InstanceListResponse
	if err := json.Unmarshal(listRaw, &listing); err != nil {
		return appwire.HostPushCredentialsResponse{}, appwire.InternalError("decode the host's instance list: " + err.Error())
	}
	if listing.WritesRefused {
		diagnostics := strings.Join(listing.Diagnostics, "; ")
		if diagnostics == "" {
			diagnostics = "the host reported no diagnostics"
		}
		return appwire.HostPushCredentialsResponse{}, appwire.InternalError(fmt.Sprintf("no credential can be pushed to %q: it cannot read its own providers.toml, so it refuses writes (%s)", host, diagnostics))
	}

	type hostEntry struct {
		name string
	}
	matched := make(map[string]hostEntry, len(listing.Instances)+len(listing.AvailableProviders))
	for _, inst := range listing.Instances {
		matched[strings.ToLower(inst.Name)] = hostEntry{name: inst.Name}
	}
	for _, provider := range listing.AvailableProviders {
		if !provider.Implicit {
			continue
		}
		if key := strings.ToLower(provider.ID); matched[key].name == "" {
			matched[key] = hostEntry{name: provider.ID}
		}
	}

	response := appwire.HostPushCredentialsResponse{Host: host, Results: make([]appwire.HostCredentialPushResult, 0, len(names))}
	for _, name := range names {
		value, ok := p.creds.Get(name)
		if !ok {
			response.Results = append(response.Results, appwire.HostCredentialPushResult{
				Instance: name,
				Action:   appwire.HostCredentialPushSkipped,
				Reason:   "the local key was cleared before it could be pushed",
			})
			continue
		}
		entry, ok := matched[strings.ToLower(name)]
		if !ok {
			response.Results = append(response.Results, appwire.HostCredentialPushResult{
				Instance: name,
				Action:   appwire.HostCredentialPushSkipped,
				Reason:   "no matching instance on the host",
			})
			continue
		}
		if !CredentialPushValueIsKey(value) {
			response.Results = append(response.Results, appwire.HostCredentialPushResult{
				Instance: name,
				Action:   appwire.HostCredentialPushSkipped,
				Reason:   "the stored value is shaped like a JSON document (it begins with a brace or a bracket) and no API key begins with either, so it cannot be told apart from a credential document: it is not sent to another host as a key, because a credential document's private material must never leave this controller",
			})
			continue
		}
		response.Results = append(response.Results, p.pushOne(ctx, remote, name, entry.name, value))
	}
	return response, nil
}

func credentialPushActionKnown(action string) bool {
	switch action {
	case appwire.HostCredentialPushAdded, appwire.HostCredentialPushUpdated,
		appwire.HostCredentialPushSkipped, appwire.HostCredentialPushFailed:
		return true
	}
	return false
}

// StoredCredentialKind names the shape of a credentials-store entry.
type StoredCredentialKind string

const (
	CredKindAPIKey       StoredCredentialKind = "api-key"
	CredKindGoogleJSON   StoredCredentialKind = "credential-json"
	CredKindUnrecognized StoredCredentialKind = "unrecognized-json"
)

// ClassifyStoredCredential names the store entry's shape, so the plan and the
// push agree about what may leave this controller.
func ClassifyStoredCredential(value string) StoredCredentialKind {
	trimmed := strings.TrimSpace(value)
	if registry.CheckCredentialJSON([]byte(trimmed)) == nil {
		return CredKindGoogleJSON
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return CredKindUnrecognized
	}
	return CredKindAPIKey
}

// CredentialPushValueIsKey reports whether a credentials-store entry may be
// sent as a Value: only an API key may leave this controller.
func CredentialPushValueIsKey(value string) bool {
	return ClassifyStoredCredential(value) == CredKindAPIKey
}

func (p *CredentialsPusher) pushOne(ctx context.Context, remote *appsource.RemoteHubSource, name, remoteName, value string) appwire.HostCredentialPushResult {
	failed := func(reason string) appwire.HostCredentialPushResult {
		return appwire.HostCredentialPushResult{Instance: name, Action: appwire.HostCredentialPushFailed, Reason: reason}
	}

	var statusRaw json.RawMessage
	if err := p.forward(ctx, remote, appwire.MethodEvenerAuthStatus, appwire.AuthStatusParams{Provider: remoteName}, &statusRaw); err != nil {
		return failed(err.Error())
	}
	var status appwire.AuthStatusResponse
	if err := json.Unmarshal(statusRaw, &status); err != nil {
		return failed("decode the host's auth status: " + err.Error())
	}

	var setRaw json.RawMessage
	if err := p.forward(ctx, remote, appwire.MethodEvenerAuthApiKeyConditionalSet, appwire.ApiKeyConditionalSetParams{
		Provider:         remoteName,
		Value:            value,
		ExpectedSource:   status.ActiveSource,
		ExpectedRevision: status.ConfigRevision,
	}, &setRaw); err != nil {
		return failed(err.Error())
	}
	var set appwire.ApiKeyConditionalSetResponse
	if err := json.Unmarshal(setRaw, &set); err != nil {
		return failed("decode the host's conditional set: " + err.Error())
	}
	if strings.TrimSpace(set.Action) == "" {
		return failed("the host answered evener/auth/apiKey/conditionalSet without an action, so whether the key landed is unknown")
	}
	if !credentialPushActionKnown(set.Action) {
		return failed(fmt.Sprintf("the host answered evener/auth/apiKey/conditionalSet with an action the report's contract does not define (%q), so whether the key landed is unknown", set.Action))
	}
	return appwire.HostCredentialPushResult{Instance: name, Action: set.Action, Reason: set.Reason}
}

func (p *CredentialsPusher) forward(ctx context.Context, remote *appsource.RemoteHubSource, method string, params any, out *json.RawMessage) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return appwire.InternalError(fmt.Sprintf("encode %s params: %v", method, err))
	}
	if IsRemoteHostAdminMutation(method) {
		return remote.AdminMutationCall(ctx, method, raw, out)
	}
	return remote.AdminCall(ctx, method, raw, out)
}
