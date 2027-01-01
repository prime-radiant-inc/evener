package identifier

import (
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// NormalizeRepository parses a raw git origin remote once and returns its
// stable identity:
//   - "host[:port]/path" for web URLs and hosted forges whose paths are
//     case-insensitive;
//   - "host[:port]//path" for absolute paths on generic SSH/scp servers;
//   - "[user@]host[:port]/~/path" for home-relative paths on generic SSH/scp
//     servers, keeping distinct login accounts apart.
//
// Credentials, query strings, fragments, default scheme ports and a trailing
// ".git" are removed. Local paths and unsupported remote shapes return "".
func NormalizeRepository(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	// A "<transport>::<address>" remote runs a helper whose command line
	// follows the two colons. Nothing in it names a host or repository path,
	// and its arguments can hold a credential, so none of it is published.
	if gitTransportRemote.MatchString(trimmed) {
		return ""
	}
	if strings.Contains(trimmed, "://") || hasURIScheme(trimmed) {
		return normalizeRepositoryURL(trimmed)
	}
	return normalizeRepositorySCP(trimmed)
}

// gitTransportRemote matches Git's "<transport>::<address>" remote syntax: a
// transport name followed by two colons, as in ext::sh -c ... or fd::17.
var gitTransportRemote = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+.-]*::`)

// hasURIScheme reports whether raw begins with a known URL scheme and colon
// even without the "//" that makes it an authority-bearing URL. Treating such
// a value as an scp remote would keep an opaque component, such as a
// credential, in the repository identity.
func hasURIScheme(raw string) bool {
	scheme, _, found := strings.Cut(raw, ":")
	if !found {
		return false
	}
	switch strings.ToLower(scheme) {
	case "file", "ftp", "ftps", "git", "http", "https", "sftp", "ssh":
		return true
	default:
		return false
	}
}

func normalizeRepositoryURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.Opaque != "" {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	defaultPorts := map[string]string{"http": "80", "https": "443", "ssh": "22", "git": "9418"}
	defaultPort, allowed := defaultPorts[scheme]
	if !allowed {
		return ""
	}
	hostname := strings.ToLower(parsed.Hostname())
	if hostname == "" || isLocalRepositoryHost(hostname) {
		return ""
	}
	host := hostname
	if port := parsed.Port(); port != "" {
		if !validRepositoryPort(port) {
			return ""
		}
		if port != defaultPort {
			host = net.JoinHostPort(hostname, port)
		}
	}
	if scheme == "ssh" {
		user := ""
		if parsed.User != nil {
			user = parsed.User.Username()
		}
		return normalizeSSHRepositoryIdentity(user, host, hostname, parsed.Path)
	}
	repoPath := normalizeRepositoryPath(parsed.Path, RepositoryPathFoldsCase(hostname))
	if repoPath == "" {
		return ""
	}
	return host + "/" + repoPath
}

func normalizeRepositorySCP(raw string) string {
	if cut := strings.IndexAny(raw, "?#"); cut >= 0 {
		raw = raw[:cut]
	}
	colon := scpPathColon(raw)
	if colon <= 0 || strings.ContainsAny(raw[:colon], "/\\") {
		return ""
	}
	hostPart := raw[:colon]
	user := ""
	if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
		user = hostPart[:at]
		if user == "" || strings.ContainsAny(user, " \t\r\n/\\@") {
			return ""
		}
		hostPart = hostPart[at+1:]
	} else if strings.ContainsRune(raw[colon+1:], '@') {
		// A userless remote's path that holds "@" may be a credential rather
		// than a path segment, and nothing here can tell which: the sanitizer
		// omits such an origin's URL for the same reason, so the identity
		// must not publish the path on its own.
		return ""
	}
	hostPart = strings.TrimSpace(hostPart)
	if len(hostPart) == 1 && isASCIIAlphaNumeric(hostPart[0]) {
		return ""
	}
	if hostPart == "." || hostPart == ".." || strings.HasPrefix(hostPart, ".") {
		return ""
	}
	// A bracketed IPv6 literal holds colons of its own, so its brackets are
	// dropped and never read as part of the host; every other bracketed value
	// names no host.
	host := strings.ToLower(hostPart)
	if literal, bracketed := strings.CutPrefix(host, "["); bracketed {
		literal, closed := strings.CutSuffix(literal, "]")
		if !closed || !strings.Contains(literal, ":") || net.ParseIP(literal) == nil {
			return ""
		}
		host = literal
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\@[]") || isLocalRepositoryHost(host) {
		return ""
	}
	return normalizeSSHRepositoryIdentity(user, host, host, raw[colon+1:])
}

// scpPathColon returns the offset of the colon separating an scp-like
// remote's host from its path, or -1 when the remote has none. Git brackets an
// IPv6 literal the way a URL does, as in git@[2001:db8::1]:repo.git, so for
// that form the separator is the colon after the closing bracket. A bracket
// that follows a colon is part of the path, as in
// gitbox.example:[archive]/tool.git.
func scpPathColon(raw string) int {
	first := strings.IndexByte(raw, ':')
	open := strings.IndexByte(raw, '[')
	if open < 0 || first >= 0 && first < open || strings.ContainsAny(raw[:open], "/\\") {
		return first
	}
	end := strings.IndexByte(raw[open:], ']')
	if end < 0 {
		return -1
	}
	colon := open + end + 1
	if colon >= len(raw) || raw[colon] != ':' {
		return -1
	}
	return colon
}

// RepositoryPathFoldsCase reports whether a git host's repository paths are
// case-insensitive and safe to fold when comparing origins.
func RepositoryPathFoldsCase(host string) bool {
	switch host {
	case "github.com", "gitlab.com", "bitbucket.org", "codeberg.org":
		return true
	default:
		return false
	}
}

// isLocalRepositoryHost rejects names and addresses whose meaning is local to
// the machine reporting them (SSH tunnels can route the same localhost port to
// different servers), so they never coalesce projects across hosts.
func isLocalRepositoryHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(strings.Trim(host, "[]")))
	host = strings.TrimSuffix(host, ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	parsed := net.ParseIP(host)
	return parsed != nil && parsed.IsLoopback()
}

func normalizeSSHRepositoryIdentity(user, host, hostname, rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	foldCase := RepositoryPathFoldsCase(hostname)
	minSegments := 1
	if foldCase {
		minSegments = 2
	}
	switch {
	case strings.HasPrefix(trimmed, "/~/"):
		return formatHomeRelativeSSHIdentity(user, host, cleanRepositoryPath(trimmed[3:], minSegments), foldCase)
	case strings.HasPrefix(trimmed, "/"):
		cleaned := cleanRepositoryPath(trimmed, minSegments)
		if cleaned == "" {
			return ""
		}
		if foldCase {
			return host + "/" + strings.ToLower(strings.TrimPrefix(cleaned, "/"))
		}
		return host + "/" + cleaned
	case strings.HasPrefix(trimmed, "~/"):
		return formatHomeRelativeSSHIdentity(user, host, cleanRepositoryPath(trimmed[2:], minSegments), foldCase)
	default:
		return formatHomeRelativeSSHIdentity(user, host, cleanRepositoryPath(trimmed, minSegments), foldCase)
	}
}

func formatHomeRelativeSSHIdentity(user, host, cleaned string, foldCase bool) string {
	if cleaned == "" {
		return ""
	}
	bare := strings.TrimPrefix(cleaned, "/")
	if foldCase {
		return host + "/" + strings.ToLower(bare)
	}
	if user != "" {
		return user + "@" + host + "/~/" + bare
	}
	return host + "/~/" + bare
}

func normalizeRepositoryPath(raw string, foldCase bool) string {
	cleaned := strings.TrimPrefix(cleanRepositoryPath(raw, 2), "/")
	if cleaned == "" {
		return ""
	}
	if foldCase {
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}

func cleanRepositoryPath(raw string, minSegments int) string {
	cleaned := path.Clean(strings.TrimSpace(raw))
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(cleaned), ".git") {
		cleaned = strings.TrimSuffix(cleaned[:len(cleaned)-len(".git")], "/")
	}
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return ""
	}
	parts := strings.Split(strings.Trim(cleaned, "/"), "/")
	if len(parts) < minSegments {
		return ""
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return ""
		}
	}
	joined := strings.Join(parts, "/")
	if strings.HasPrefix(cleaned, "/") {
		return "/" + joined
	}
	return joined
}

// RepositoryProjectIDForScope is the navigation key for a repository
// coalesced across hosts within one navigation catalog. It hashes the exact
// normalized identity produced by NormalizeRepository with the catalog scope,
// so active and archived rows cannot share a key.
func RepositoryProjectIDForScope(repository, scope string) string {
	if repository == "" {
		return ""
	}
	seed := "repository\x00" + repository
	if scope != "" {
		seed = "repository\x00" + scope + "\x00" + repository
	}
	return projectIDFromReadable(readableProjectPath(repository), seed)
}

// SourceProjectIDForScope is the navigation key for a project row that
// recorded no repository and shares its directory key with a row that
// recorded one. With no repository to tell the rows apart, the key hashes the
// directory key and the row's owning sources with the catalog scope, so it
// equals neither the bare directory key nor a repository's key.
func SourceProjectIDForScope(directoryKey string, sources []string, scope string) string {
	seed := "sources\x00" + scope + "\x00" + directoryKey + "\x00" + strings.Join(sources, "\x00")
	return projectIDFromReadable(readableProjectPath(directoryKey), seed)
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
