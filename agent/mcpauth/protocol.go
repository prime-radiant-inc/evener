package mcpauth

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/url"
	"slices"
	"strings"
	"unicode"
)

// AuthErrorKind classifies a typed MCP OAuth failure.
type AuthErrorKind string

// NeedsUserAuth reports whether kind requires user action to restore access.
func (k AuthErrorKind) NeedsUserAuth() bool {
	switch k {
	case ErrKindNeedsAuth, ErrKindReauthRequired, ErrKindInsufficientScope, ErrKindClientRequired:
		return true
	default:
		return false
	}
}

const (
	ErrKindNeedsAuth         AuthErrorKind = "needs_auth"
	ErrKindReauthRequired    AuthErrorKind = "reauth_required"
	ErrKindInsufficientScope AuthErrorKind = "insufficient_scope"
	ErrKindTransient         AuthErrorKind = "transient"
	ErrKindConfiguration     AuthErrorKind = "configuration"
	ErrKindClientRequired    AuthErrorKind = "client_required"
	ErrKindEndpointMoved     AuthErrorKind = "endpoint_moved"
	ErrKindFlowExpired       AuthErrorKind = "flow_expired"
)

// AuthError is a structured MCP OAuth failure whose message carries only
// sanitized diagnostic detail.
type AuthError struct {
	Kind     AuthErrorKind
	Issuer   string
	Resource string
	Scopes   []string
	Message  string
	Err      error
}

// Error includes the error kind, issuer, resource, and sanitized scope tokens
// when set, plus the sanitized message. It never includes the wrapped error
// text.
func (e *AuthError) Error() string {
	if e == nil {
		return "oauth error"
	}
	var b strings.Builder
	b.WriteString("oauth")
	if e.Kind != "" {
		b.WriteString(" ")
		b.WriteString(string(e.Kind))
	}
	if issuer := SanitizeURLForDisplay(e.Issuer); issuer != "" {
		b.WriteString(" issuer=")
		b.WriteString(issuer)
	}
	if resource := SanitizeURLForDisplay(e.Resource); resource != "" {
		b.WriteString(" resource=")
		b.WriteString(resource)
	}
	if scopes := sanitizedErrorScopes(e.Scopes); len(scopes) > 0 {
		b.WriteString(" scopes=")
		b.WriteString(strings.Join(scopes, ","))
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	return b.String()
}

// SanitizeURLForDisplay strips userinfo, query parameters, and fragments from
// raw so URL-borne credentials never reach rendered errors, structured logs, or
// CLI prompts. Exact URLs stay intact for protocol requests and store lookups.
func SanitizeURLForDisplay(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return sanitizeURLFallback(raw)
	}
	u.User, u.RawQuery, u.Fragment, u.RawFragment = nil, "", "", ""
	u.ForceQuery = false
	return u.String()
}

func sanitizeURLFallback(raw string) string {
	if prefix, rest, ok := strings.Cut(raw, "://"); ok {
		if end := strings.IndexAny(rest, "/?#"); end >= 0 {
			authority := rest[:end]
			if _, host, hasUser := strings.CutLast(authority, "@"); hasUser {
				raw = prefix + "://" + host + rest[end:]
			}
		} else if _, host, hasUser := strings.CutLast(rest, "@"); hasUser {
			raw = prefix + "://" + host
		}
	}
	if cut := strings.IndexAny(raw, "?#"); cut >= 0 {
		raw = raw[:cut]
	}
	return raw
}

const (
	maxErrorScopes          = 32
	maxErrorScopeLength     = 128
	maxChallengeScopes      = maxErrorScopes
	maxChallengeScopeLength = maxErrorScopeLength
)

func sanitizedErrorScopes(scopes []string) []string {
	return sanitizeChallengeScopes(scopes)
}

func sanitizeChallengeScopes(scopes []string) []string {
	if len(scopes) == 0 {
		return nil
	}
	clean := make([]string, 0, min(len(scopes), maxChallengeScopes))
	for _, scope := range scopes {
		if len(clean) >= maxChallengeScopes {
			break
		}
		if len(scope) > maxChallengeScopeLength || !isValidScopeToken(scope) || slices.Contains(clean, scope) {
			continue
		}
		clean = append(clean, scope)
	}
	return clean
}

// Unwrap returns the underlying cause when one was wrapped.
func (e *AuthError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Challenge is one parsed WWW-Authenticate challenge. Scheme and parameter
// names are lowercased; parameter values are unquoted and unescaped.
type Challenge struct {
	Scheme string
	Params map[string]string
}

type challengeParser struct {
	input           string
	pos             int
	quoteCandidates []int
	noRecover       bool
}

func isHTTPTokenChar(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

func isToken68Char(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '-', '.', '_', '~', '+', '/':
		return true
	default:
		return false
	}
}

func isOWS(c byte) bool {
	return c == ' ' || c == '\t'
}

func (p *challengeParser) eof() bool {
	return p.pos >= len(p.input)
}

func (p *challengeParser) peek() byte {
	return p.input[p.pos]
}

func (p *challengeParser) skipOWS() {
	for p.pos < len(p.input) && isOWS(p.input[p.pos]) {
		p.pos++
	}
}

func (p *challengeParser) skipSeparators() {
	for p.pos < len(p.input) && (isOWS(p.input[p.pos]) || p.input[p.pos] == ',') {
		p.pos++
	}
}

func (p *challengeParser) readToken() string {
	start := p.pos
	for p.pos < len(p.input) && isHTTPTokenChar(p.input[p.pos]) {
		p.pos++
	}
	return p.input[start:p.pos]
}

// readToken68 consumes a token68 challenge credential when the next item is
// not an auth-param. It requires a comma or end of header after the optional
// padding and whitespace.
func (p *challengeParser) readToken68() (string, bool) {
	start := p.pos
	i := start
	for i < len(p.input) && isToken68Char(p.input[i]) {
		i++
	}
	if i == start {
		return "", false
	}
	for i < len(p.input) && p.input[i] == '=' {
		i++
	}
	j := i
	for j < len(p.input) && isOWS(p.input[j]) {
		j++
	}
	if j < len(p.input) && p.input[j] != ',' {
		return "", false
	}
	token := p.input[start:i]
	p.pos = i
	return token, true
}

// looksLikeChallengeStart reports whether s begins with a scheme that is not
// an auth-param, so comma-separated lists can be split into challenges.
func looksLikeChallengeStart(s string) bool {
	p := &challengeParser{input: s}
	p.skipOWS()
	if p.readToken() == "" {
		return false
	}
	if p.eof() || p.peek() == ',' {
		return true
	}
	if !isOWS(p.peek()) {
		return false
	}
	p.skipOWS()
	if p.eof() || p.peek() == ',' {
		return true
	}
	return p.peek() != '='
}

// recoverChallenge moves to the start of the next plausible challenge after
// malformed input, so one bad challenge does not hide a co-resident valid one.
func (p *challengeParser) recoverChallenge() {
	if p.noRecover {
		return
	}
	if len(p.quoteCandidates) > 0 {
		p.pos = p.quoteCandidates[0]
		p.quoteCandidates = nil
		return
	}
	s := p.input
	for i := p.pos; i < len(s); i++ {
		if s[i] != ',' {
			continue
		}
		j := i + 1
		for j < len(s) && isOWS(s[j]) {
			j++
		}
		if looksLikeChallengeStart(s[j:]) {
			p.pos = j
			return
		}
	}
	p.pos = len(s)
}

// recoverQuotedCandidate checks whether an apparent closing quote inside a
// malformed challenge was actually the opening quote of a valid co-resident
// challenge following an unterminated quote. A candidate is accepted only when
// a strict (no-recovery) parse from that candidate succeeds and consumes past
// closeQuotePos, preventing rewinding into genuinely closed quoted values.
func (p *challengeParser) recoverQuotedCandidate(closeQuotePos int) (int, bool) {
	for _, candidate := range p.quoteCandidates {
		spec := &challengeParser{
			input:     p.input,
			pos:       candidate,
			noRecover: true,
		}
		if _, ok := spec.parseChallenge(); ok && spec.pos > closeQuotePos {
			return candidate, true
		}
	}
	return 0, false
}

// ParseWWWAuthenticate parses every valid challenge in the headers, skipping
// malformed challenges without dropping co-resident valid ones.
func ParseWWWAuthenticate(headers []string) []Challenge {
	challenges := make([]Challenge, 0)
	for _, header := range headers {
		p := &challengeParser{input: header}
		for {
			p.skipSeparators()
			if p.eof() {
				break
			}
			start := p.pos
			challenge, ok := p.parseChallenge()
			if ok {
				challenges = append(challenges, challenge)
			}
			if p.pos <= start {
				p.pos = start + 1
				p.recoverChallenge()
			}
		}
	}
	return challenges
}

func (p *challengeParser) parseChallenge() (Challenge, bool) {
	p.quoteCandidates = nil
	scheme := p.readToken()
	if scheme == "" {
		p.recoverChallenge()
		return Challenge{}, false
	}
	challenge := Challenge{
		Scheme: strings.ToLower(scheme),
		Params: make(map[string]string),
	}
	if p.eof() {
		return challenge, true
	}
	switch {
	case p.peek() == ',':
		return challenge, true
	case isOWS(p.peek()):
		p.skipOWS()
	default:
		p.recoverChallenge()
		return Challenge{}, false
	}
	if p.eof() || p.peek() == ',' {
		return challenge, true
	}
	if _, ok := p.readToken68(); ok {
		return challenge, true
	}
	return p.parseParams(challenge)
}

func (p *challengeParser) parseParams(challenge Challenge) (Challenge, bool) {
	for {
		p.skipOWS()
		if p.eof() {
			return challenge, true
		}
		if p.peek() == ',' {
			p.skipSeparators()
			if p.eof() {
				return challenge, true
			}
			if looksLikeChallengeStart(p.input[p.pos:]) {
				return challenge, true
			}
		}
		name := p.readToken()
		if name == "" {
			p.recoverChallenge()
			return Challenge{}, false
		}
		p.skipOWS()
		if p.eof() || p.peek() != '=' {
			p.recoverChallenge()
			return Challenge{}, false
		}
		p.pos++
		p.skipOWS()
		value, closeQuotePos, ok := p.readParamValue()
		if !ok {
			p.recoverChallenge()
			return Challenge{}, false
		}
		challenge.Params[strings.ToLower(name)] = value
		p.skipOWS()
		if p.eof() {
			p.quoteCandidates = nil
			return challenge, true
		}
		if p.peek() != ',' {
			if closeQuotePos >= 0 && !p.noRecover {
				if pos, recovered := p.recoverQuotedCandidate(closeQuotePos); recovered {
					p.pos = pos
					p.quoteCandidates = nil
					return Challenge{}, false
				}
			}
			p.quoteCandidates = nil
			p.recoverChallenge()
			return Challenge{}, false
		}
		p.quoteCandidates = nil
	}
}

func (p *challengeParser) readParamValue() (string, int, bool) {
	p.quoteCandidates = nil
	if p.eof() {
		return "", -1, false
	}
	if p.peek() != '"' {
		start := p.pos
		for p.pos < len(p.input) && isHTTPTokenChar(p.input[p.pos]) {
			p.pos++
		}
		if p.pos == start {
			return "", -1, false
		}
		return p.input[start:p.pos], -1, true
	}
	p.pos++
	var b strings.Builder
	for p.pos < len(p.input) {
		c := p.input[p.pos]
		switch c {
		case '"':
			closeQuotePos := p.pos
			p.pos++
			return b.String(), closeQuotePos, true
		case '\\':
			if p.pos+1 >= len(p.input) {
				p.pos = len(p.input)
				return "", -1, false
			}
			b.WriteByte(p.input[p.pos+1])
			p.pos += 2
		case ',':
			j := p.pos + 1
			for j < len(p.input) && isOWS(p.input[j]) {
				j++
			}
			if looksLikeChallengeStart(p.input[j:]) {
				p.quoteCandidates = append(p.quoteCandidates, j)
			}
			b.WriteByte(c)
			p.pos++
		default:
			b.WriteByte(c)
			p.pos++
		}
	}
	return "", -1, false
}

// BearerChallenge returns the first valid Bearer challenge carrying a
// resource_metadata or scope parameter, falling back to the first valid Bearer
// challenge across headers when none carries either.
func BearerChallenge(headers []string) (Challenge, bool) {
	var (
		fallback Challenge
		hasFirst bool
	)
	for _, challenge := range ParseWWWAuthenticate(headers) {
		if !strings.EqualFold(challenge.Scheme, "bearer") {
			continue
		}
		if challenge.Params["resource_metadata"] != "" || challenge.Params["scope"] != "" {
			return challenge, true
		}
		if !hasFirst {
			fallback = challenge
			hasFirst = true
		}
	}
	return fallback, hasFirst
}

// InsufficientScopeScopes returns the scope list from an insufficient-scope
// Bearer challenge when error is insufficient_scope or absent.
func InsufficientScopeScopes(ch Challenge) ([]string, bool) {
	if !strings.EqualFold(ch.Scheme, "bearer") {
		return nil, false
	}
	if errorCode, ok := ch.Params["error"]; ok && errorCode != "" && errorCode != "insufficient_scope" {
		return nil, false
	}
	scopeText, ok := ch.Params["scope"]
	if !ok {
		return nil, false
	}
	scopes := sanitizeChallengeScopes(strings.Fields(scopeText))
	if len(scopes) == 0 {
		return nil, false
	}
	return scopes, true
}

// CanonicalEndpoint normalizes an MCP endpoint URL to the identity used for
// credential storage and protocol validation.
func CanonicalEndpoint(raw string) (string, error) {
	if strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return "", newConfigValidationError("oauth: endpoint must not contain whitespace")
	}
	if raw == "" {
		return "", newConfigValidationError("oauth: endpoint is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", newConfigValidationError("oauth: endpoint is not a valid URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", newConfigValidationError("oauth: endpoint must use http or https")
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", newConfigValidationError("oauth: endpoint must include a host")
	}
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	parsed.Scheme = scheme
	switch {
	case port != "":
		parsed.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		parsed.Host = "[" + host + "]"
	default:
		parsed.Host = host
	}
	parsed.User = nil
	parsed.Fragment = ""
	parsed.RawFragment = ""
	if escaped := parsed.EscapedPath(); strings.HasSuffix(escaped, "/") {
		trimmed := strings.TrimRight(escaped, "/")
		if trimmed == "" {
			parsed.Path = ""
			parsed.RawPath = ""
		} else {
			unescaped, err := url.PathUnescape(trimmed)
			if err != nil {
				return "", newConfigValidationError("oauth: endpoint is not a valid URL")
			}
			parsed.Path = unescaped
			parsed.RawPath = ""
			if trimmed != unescaped {
				parsed.RawPath = trimmed
			}
		}
	}
	return parsed.String(), nil
}

// DeriveIssuerRedirectURI derives an issuer-specific callback path under a
// loopback redirect URI for authorization-server mix-up defense.
func DeriveIssuerRedirectURI(baseRedirectURI, issuer string) (string, error) {
	if err := validateRedirectURI(baseRedirectURI); err != nil {
		return "", err
	}
	if strings.TrimSpace(issuer) == "" {
		return "", newConfigValidationError("oauth: issuer is required")
	}
	parsed, err := url.Parse(baseRedirectURI)
	if err != nil {
		return "", newConfigValidationError("oauth: redirectUri is not a valid URL")
	}
	if !isLoopbackRedirectHost(parsed.Hostname()) {
		return "", newConfigValidationError("oauth: issuer-specific redirect URI requires a loopback redirect URI")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/" + issuerRedirectKey(issuer)
	parsed.RawPath = ""
	return parsed.String(), nil
}

func issuerRedirectKey(issuer string) string {
	sum := sha256.Sum256([]byte(issuer))
	return hex.EncodeToString(sum[:])
}
