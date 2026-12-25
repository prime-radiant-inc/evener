package appwire

// SignInEntry describes one client that holds its own revocable hub sign-in.
type SignInEntry struct {
	// ID names the sign-in for evener/signIn/revoke. It grants no access.
	ID string `json:"id"`
	// Name is what a paired device was called when its user approved it. It is
	// empty for any other sign-in.
	Name string `json:"name,omitempty"`
	// UserAgent is what the client called itself when it signed in.
	UserAgent string `json:"userAgent"`
	// CreatedAt is Unix milliseconds: when the client signed in or, until an
	// approved device first connects, when it was approved.
	CreatedAt int64 `json:"createdAt"`
	// LastUsedAt is Unix milliseconds, recorded at most once a day. It is zero for
	// an approved device that has not connected yet.
	LastUsedAt int64 `json:"lastUsedAt"`
	// Current marks the sign-in this connection was opened with.
	Current bool `json:"current,omitempty"`
}

type SignInListResponse struct {
	SignIns []SignInEntry `json:"signIns"`
}

type SignInRevokeParams struct {
	ID string `json:"id"`
}

type SignInCreateLinkResponse struct {
	// Path is relative to the hub's origin. It signs in one browser, once.
	Path string `json:"path"`
	// ExpiresAt is Unix milliseconds.
	ExpiresAt int64 `json:"expiresAt"`
}
