package identifier

import (
	"net/url"
	"strings"
)

// SanitizeGitRemote strips credentials from a remote URL before it crosses
// AppWire. `git remote get-url origin` returns the configured URL verbatim, and
// a remote can carry a secret in more than one place: a password in userinfo
// (https://user:token@host/owner/repo.git), a query string
// (https://host/owner/repo.git?token=secret), or a fragment. HTTP(S) userinfo
// and every password are dropped; the scheme, host and path build a forge
// link. A generic SSH home-relative origin also keeps its SSH username because
// that account selects the home directory repository coalescing compares.
//
// A scheme-less, scp-like remote (git@host:owner/repo.git) is returned
// unchanged: its leading `user@` is part of the address rather than a
// credential, and the frontend's parser needs it. A userless scp-like remote
// (host:owner/repo.git) is emitted with an ssh:// authority so it stays
// credential-free and linkable. Anything else yields "" - a URL this function
// cannot inspect is one it cannot promise is credential-free, and a local path
// is a remote the frontend cannot turn into a link anyway. The net contract is
// an allowlist: only an authority-bearing URL (sanitized) or an scp-like
// remote leaves here.
func SanitizeGitRemote(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.Contains(trimmed, "://") {
		// A query or fragment is not part of a git remote address, and a
		// `?token=...` there would otherwise cross AppWire untouched: the
		// scheme-less branch cannot rely on url.Parse to drop it. Cutting first
		// also keeps the shape check below honest: `git@host:?token=...` must be
		// judged on the pathless remainder it actually is.
		if cut := strings.IndexAny(trimmed, "?#"); cut >= 0 {
			trimmed = trimmed[:cut]
		}
		if looksLikeScpRemote(trimmed) {
			return trimmed
		}
		if looksLikeUserlessScpRemote(trimmed) {
			return userlessScpRemoteURL(trimmed)
		}
		// A scheme with no authority (https:token@host/path) is a shape this
		// function cannot parse: there is no way to tell which part of it is a
		// credential, so it fails closed exactly like an unparseable scheme URL.
		if hasOpaqueScheme(trimmed) {
			return ""
		}
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	// A scheme with an empty authority (https:///user:token@host/path) parses
	// with the credential sitting in the PATH rather than in userinfo, so
	// clearing User would leave it in place. There is no host to build a link
	// from either, so this fails closed like the other opaque shapes.
	if parsed.Host == "" {
		return ""
	}
	// A generic SSH home-relative origin resolves under the account's home
	// directory, so keep its username while still stripping any password. Every
	// other URL drops userinfo: absolute paths and hosted forges do not depend
	// on the login, and HTTP userinfo is a credential.
	preserveSSHUser := strings.EqualFold(parsed.Scheme, "ssh") && strings.HasPrefix(parsed.Path, "/~/") &&
		!RepositoryPathFoldsCase(strings.ToLower(parsed.Hostname()))
	if preserveSSHUser && parsed.User != nil {
		if username := parsed.User.Username(); username != "" {
			parsed.User = url.User(username)
		} else {
			parsed.User = nil
		}
	} else {
		parsed.User = nil
	}
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String()
}

// looksLikeScpRemote reports whether value is git's scheme-less scp-like remote
// syntax, `user@host:owner/repo.git`. It mirrors the frontend parser's own
// SCP_LIKE pattern and its owner/repository requirement - a user with no path
// separator or whitespace, a host with no separator, and at least two path
// segments - so the hub never emits a shape the browser cannot turn into a
// link, and never mistakes a local path for a remote.
func looksLikeScpRemote(value string) bool {
	const separatorOrSpace = "/ \t\n\v\f\r"
	user, rest, found := strings.Cut(value, "@")
	if !found || user == "" || strings.ContainsAny(user, separatorOrSpace) || strings.Contains(user, ":") {
		return false
	}
	host, path, found := strings.Cut(rest, ":")
	if !found || host == "" || strings.ContainsAny(host, separatorOrSpace) {
		return false
	}
	// A repo page needs an owner and a repository on hosted forges;
	// `host:repo.git` is not one. Generic SSH servers may host a bare
	// repository at a single segment.
	segments := 0
	for segment := range strings.SplitSeq(path, "/") {
		if segment != "" {
			segments++
		}
	}
	if RepositoryPathFoldsCase(host) {
		return segments >= 2
	}
	return segments >= 1
}

// looksLikeUserlessScpRemote reports whether value is git's userless
// scheme-less scp spelling, `host:owner/repo.git`. Only a dotted host (or
// localhost) is accepted so a scheme with no authority and a credential in its
// path still fails closed, and a drive-like single-letter host stays a local
// path.
func looksLikeUserlessScpRemote(value string) bool {
	host, repoPath, found := strings.Cut(value, ":")
	if !found || host == "" || host == "." || host == ".." || strings.HasPrefix(host, ".") ||
		strings.ContainsAny(host, "/\\ \t\n\v\f\r@") {
		return false
	}
	if len(host) == 1 && ((host[0] >= 'a' && host[0] <= 'z') || (host[0] >= 'A' && host[0] <= 'Z')) {
		return false
	}
	if !strings.Contains(host, ".") && host != "localhost" {
		if isKnownURISchemeHost(host) || !strings.HasPrefix(repoPath, "/") {
			return false
		}
	}
	if strings.ContainsAny(repoPath, "@") {
		return false
	}
	segments := 0
	for segment := range strings.SplitSeq(repoPath, "/") {
		if segment != "" {
			segments++
		}
	}
	if RepositoryPathFoldsCase(host) {
		return segments >= 2
	}
	return segments >= 1
}

func isKnownURISchemeHost(host string) bool {
	switch strings.ToLower(host) {
	case "file", "http", "https", "ssh", "git", "ftp", "ftps", "sftp":
		return true
	default:
		return false
	}
}

func userlessScpRemoteURL(value string) string {
	host, repoPath, _ := strings.Cut(value, ":")
	if RepositoryPathFoldsCase(host) {
		return "ssh://" + host + "/" + strings.TrimPrefix(repoPath, "/")
	}
	if strings.HasPrefix(repoPath, "/") || strings.HasPrefix(repoPath, "~/") {
		return "ssh://" + host + "/" + strings.TrimPrefix(repoPath, "/")
	}
	return "ssh://" + host + "/~/" + repoPath
}

// hasOpaqueScheme reports whether value starts with a URL scheme (RFC 3986:
// ALPHA *( ALPHA / DIGIT / "+" / "-" / "." ) ":") and so names a URL whose
// authority this package never got to parse - the caller sees a scheme-less
// string only because the "//" is missing. A scp-like remote's `user@host:`
// prefix cannot match: '@' and ':' are not scheme characters.
func hasOpaqueScheme(value string) bool {
	colon := strings.IndexByte(value, ':')
	if colon <= 0 {
		return false
	}
	for i := range colon {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}
