package main

import (
	"fmt"
	"strings"
	"time"
)

// authStatusFields is the field set the compact key=value auth status line
// renders, extracted from whichever provider's AuthStatus is being shown.
// The caller owns the provider-specific parts: the source label's spelling
// and fallback, and whether the record is OAuth (which gates the
// refresh/login flags).
type authStatusFields struct {
	SignedIn     bool
	Source       string
	Email        string
	AccountID    string
	WorkspaceID  string
	Expiry       time.Time
	OAuthRecord  bool
	NeedsRefresh bool
	NeedsLogin   bool
}

// formatAuthStatusLine renders the compact key=value status line the openai
// and github-copilot commands share: state and source always, then the
// optional fields in a fixed order, joined by single spaces. Empty fields
// are omitted; a zero expiry is omitted; the OAuth refresh/login flags
// render only for an OAuth record.
func formatAuthStatusLine(f authStatusFields) string {
	state := "signed-out"
	if f.SignedIn {
		state = "signed-in"
	}
	parts := []string{"state=" + state, "source=" + f.Source}
	if f.Email != "" {
		parts = append(parts, "email="+f.Email)
	}
	if f.AccountID != "" {
		parts = append(parts, "account_id="+f.AccountID)
	}
	if f.WorkspaceID != "" {
		parts = append(parts, "workspace_id="+f.WorkspaceID)
	}
	if !f.Expiry.IsZero() {
		parts = append(parts, "expiry="+f.Expiry.UTC().Format("2006-01-02T15:04:05Z"))
	}
	if f.OAuthRecord {
		parts = append(parts,
			fmt.Sprintf("needs_refresh=%t", f.NeedsRefresh),
			fmt.Sprintf("needs_login=%t", f.NeedsLogin),
		)
	}
	return strings.Join(parts, " ")
}
