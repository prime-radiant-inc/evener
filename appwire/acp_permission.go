package appwire

// ACPPermission carries the options offered by the live ACP agent. The request
// ID belongs to a single running worker and is never replayed after restart.
type ACPPermission struct {
	RequestID string                `json:"requestId"`
	Title     string                `json:"title"`
	Options   []ACPPermissionOption `json:"options"`
}

type ACPPermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type ACPPermissionResolveParams struct {
	Ref       string `json:"ref"`
	RequestID string `json:"requestId"`
	OptionID  string `json:"optionId"`
}

// UnmarshalJSON excludes actor metadata from this human-only procedure.
func (p *ACPPermissionResolveParams) UnmarshalJSON(raw []byte) error {
	type fields ACPPermissionResolveParams
	return decodeStrictJSON(raw, (*fields)(p))
}

type ACPPermissionsChangedParams struct {
	Ref         string          `json:"ref"`
	ThreadID    string          `json:"threadId"`
	Permissions []ACPPermission `json:"permissions,omitempty"`
}
