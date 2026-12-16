package identifier

import (
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// NormalizeRepository returns the stable identity of a raw git origin remote:
// "host[:port]/path" with credentials, query, fragment, default scheme ports
// and a trailing ".git" removed. Host names are lowercased; repository paths
// are lowercased only on forges whose paths are case-insensitive. It returns
// "" for local paths and remotes that are not an allowlisted network
// repository URL or scp-like form, so unrelated working directories never
// coalesce by accident.
func NormalizeRepository(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		return normalizeRepositoryURL(trimmed)
	}
	return normalizeRepositorySCP(trimmed)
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
	hostname := strings.ToLower(parsed.Hostname())
	if hostname == "" {
		return ""
	}
	host := hostname
	if port := parsed.Port(); port != "" && port != defaultPort {
		host = net.JoinHostPort(hostname, port)
	}
	repoPath := normalizeRepositoryPath(parsed.Path, repositoryPathFoldsCase(hostname))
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
	hostPart = strings.TrimSpace(hostPart)
	if len(hostPart) == 1 && isASCIIAlphaNumeric(hostPart[0]) {
		return ""
	}
	if hostPart == "." || hostPart == ".." || strings.HasPrefix(hostPart, ".") {
		return ""
	}
	host := strings.ToLower(hostPart)
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\") {
		return ""
	}
	repoPath := normalizeRepositoryPath(raw[colon+1:], repositoryPathFoldsCase(host))
	if repoPath == "" {
		return ""
	}
	return host + "/" + repoPath
}

func repositoryPathFoldsCase(host string) bool {
	switch host {
	case "github.com", "gitlab.com", "bitbucket.org", "codeberg.org":
		return true
	default:
		return false
	}
}

func normalizeRepositoryPath(raw string, foldCase bool) string {
	cleaned := strings.TrimSpace(raw)
	cleaned = path.Clean("/" + strings.TrimLeft(cleaned, "/"))
	cleaned = strings.Trim(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(cleaned), ".git") {
		cleaned = strings.TrimSuffix(cleaned[:len(cleaned)-len(".git")], "/")
	}
	if foldCase {
		cleaned = strings.ToLower(cleaned)
	}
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

// RepositoryProjectIDForScope is the navigation key for a repository
// coalesced across hosts within one navigation catalog. A normalized identity
// is accepted directly, without re-parsing it as a raw remote, so single-label
// SSH hosts keep their identity; scope keeps active and archived rows from
// sharing a key.
func RepositoryProjectIDForScope(repository, scope string) string {
	return repositoryProjectID(repository, scope)
}

func repositoryProjectID(repository, scope string) string {
	normalized := normalizeRepositoryIdentity(repository)
	if normalized == "" {
		normalized = NormalizeRepository(repository)
	}
	if normalized == "" {
		return ""
	}
	seed := "repository\x00" + normalized
	if scope != "" {
		seed = "repository\x00" + scope + "\x00" + normalized
	}
	return projectIDFromReadable(readableProjectPath(normalized), seed)
}

// normalizeRepositoryIdentity accepts the canonical host[:port]/path form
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
	hostname := host
	if strings.Contains(host, ":") {
		var port string
		var err error
		hostname, port, err = net.SplitHostPort(host)
		if err != nil || hostname == "" || !validRepositoryPort(port) {
			return ""
		}
	}
	repoPath := normalizeRepositoryPath(trimmed[slash+1:], repositoryPathFoldsCase(hostname))
	if repoPath == "" {
		return ""
	}
	return host + "/" + repoPath
}

func validRepositoryPort(port string) bool {
	if port == "" {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	value, err := strconv.Atoi(port)
	return err == nil && value > 0 && value <= 65535
}
