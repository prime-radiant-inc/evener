package identifier

import (
	"net"
	"net/url"
	"path"
	"strings"
)

// NormalizeRepository returns the stable identity of a git origin remote:
// lowercased "host[:port]/path" with credentials, query, fragment, default
// scheme ports and a trailing ".git" removed. It returns "" for local paths
// and remotes that are not an allowlisted network repository URL or scp-like
// form, so unrelated working directories never coalesce by accident.
func NormalizeRepository(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		return normalizeRepositoryURL(trimmed)
	}
	if host, _, ok := strings.Cut(trimmed, "/"); ok && looksLikeCanonicalRepositoryHost(host) {
		if canonical := normalizeRepositoryIdentity(trimmed); canonical != "" {
			return canonical
		}
	}
	return normalizeRepositorySCP(trimmed)
}

func looksLikeCanonicalRepositoryHost(host string) bool {
	if host == "" || host == "." || host == ".." || strings.HasPrefix(host, ".") || strings.ContainsAny(host, " \t\r\n@\\") {
		return false
	}
	if host == "localhost" || strings.Contains(host, ".") {
		return true
	}
	_, port, err := net.SplitHostPort(host)
	return err == nil && port != ""
}

func normalizeRepositoryURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	defaultPorts := map[string]string{"http": "80", "https": "443", "ssh": "22", "git": "9418"}
	defaultPort, allowed := defaultPorts[scheme]
	if !allowed {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return ""
	}
	if port := parsed.Port(); port != "" && port != defaultPort {
		host = net.JoinHostPort(host, port)
	}
	repoPath := normalizeRepositoryPath(parsed.Path)
	if repoPath == "" {
		return ""
	}
	return host + "/" + repoPath
}

func normalizeRepositorySCP(raw string) string {
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 || strings.ContainsAny(raw[:colon], "/\\") {
		return ""
	}
	hostPart := raw[:colon]
	if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
		if at == len(hostPart)-1 {
			return ""
		}
		hostPart = hostPart[at+1:]
	}
	if len(hostPart) == 1 && isASCIIAlphaNumeric(hostPart[0]) {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(hostPart))
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\") {
		return ""
	}
	repoPath := normalizeRepositoryPath(raw[colon+1:])
	if repoPath == "" {
		return ""
	}
	return host + "/" + repoPath
}

func normalizeRepositoryPath(raw string) string {
	cleaned := strings.TrimSpace(raw)
	cleaned = path.Clean("/" + strings.TrimLeft(cleaned, "/"))
	cleaned = strings.Trim(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(cleaned), ".git") {
		cleaned = strings.TrimSuffix(cleaned[:len(cleaned)-len(".git")], "/")
	}
	cleaned = strings.ToLower(cleaned)
	if cleaned == "" {
		return ""
	}
	parts := strings.Split(cleaned, "/")
	if len(parts) < 2 {
		return ""
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return ""
		}
	}
	return cleaned
}

// RepositoryProjectID is the navigation key for a repository coalesced across
// hosts. It has the same readable-plus-digest shape as a path-derived project
// ID, with a domain-separated digest so it cannot collide with one.
func RepositoryProjectID(repository string) string {
	return repositoryProjectID(repository, "")
}

// RepositoryProjectIDForScope scopes a coalesced repository key to one
// navigation catalog so the same repository can have independent active and
// archived rows without sharing a key.
func RepositoryProjectIDForScope(repository, scope string) string {
	return repositoryProjectID(repository, scope)
}

func repositoryProjectID(repository, scope string) string {
	normalized := NormalizeRepository(repository)
	if normalized == "" {
		return ""
	}
	seed := "repository\x00" + normalized
	if scope != "" {
		seed = "repository\x00" + scope + "\x00" + normalized
	}
	return projectIDFromReadable(readableProjectPath(normalized), seed)
}

// normalizeRepositoryIdentity accepts the canonical host/path form
// NormalizeRepository produces, so callers holding an already-normalized
// identity can key it directly.
func normalizeRepositoryIdentity(raw string) string {
	trimmed := strings.TrimSpace(raw)
	slash := strings.IndexByte(trimmed, '/')
	if slash <= 0 {
		return ""
	}
	host := strings.ToLower(trimmed[:slash])
	if host == "" || host == "." || host == ".." || strings.HasPrefix(host, ".") || strings.ContainsAny(host, " \t\r\n@\\") {
		return ""
	}
	if _, _, err := net.SplitHostPort(host); err != nil && strings.Contains(host, ":") {
		return ""
	}
	repoPath := normalizeRepositoryPath(trimmed[slash+1:])
	if repoPath == "" {
		return ""
	}
	return host + "/" + repoPath
}
