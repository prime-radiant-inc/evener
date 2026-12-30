package notes

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
)

// canonicalSessionURL resolves raw against cwd (bare paths) and normalizes:
// http(s) lowercases scheme+host, drops default ports, collapses a trailing
// slash on an empty path, and drops the fragment. Bare paths and file:/// URLs
// resolve to file:/// absolute forms checked against the session scope: the
// working directory plus extraRoots, the retained roots (artifacts, scratch)
// the hub's document routes serve beside it. It rejects non-http(s)/file
// schemes and over-length url/label values.
func canonicalSessionURL(raw, cwd string, extraRoots ...string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("urls/add: empty URL")
	}
	// A stored URL is printed by terminals (the TUI details drawer, the notes
	// tool output) and sent to the model, so a control character in the raw
	// input is refused rather than carried: url.Parse rejects ASCII controls but
	// accepts a C1 control, and it keeps one in RawQuery verbatim, which is how
	// a CSI introducer could reach a terminal from a stored link.
	if idx := strings.IndexFunc(trimmed, unicode.IsControl); idx >= 0 {
		control, _ := utf8.DecodeRuneInString(trimmed[idx:])
		return "", fmt.Errorf("urls/add: URL contains the control character %q", control)
	}
	if utf8.RuneCountInString(trimmed) > sessionURLMaxLen {
		return "", fmt.Errorf("urls/add: URL exceeds %d characters", sessionURLMaxLen)
	}
	lowered := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lowered, "http://") || strings.HasPrefix(lowered, "https://"):
		return canonicalHTTPURL(trimmed)
	case strings.HasPrefix(lowered, "file://"):
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return "", fmt.Errorf("urls/add: invalid file URL %q: %w", raw, err)
		}
		if parsed.Host != "" && parsed.Host != "localhost" {
			return "", fmt.Errorf("urls/add: file URL host %q is not supported", parsed.Host)
		}
		// Query and fragment are not path content: without this gate
		// "file:///tmp/foo?bar" and "file:///tmp/foo#frag" would collapse to
		// "file:///tmp/foo", silently dropping the caller's input.
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", fmt.Errorf("urls/add: file URL %q must not carry a query or fragment", raw)
		}
		// Decode URL syntax before the scope check; bare paths stay literal.
		return canonicalFilePath(parsed.Path, cwd, extraRoots, raw)
	default:
		// Any explicit scheme that is not http(s) or file is rejected here,
		// BEFORE the bare-path fallback: inputs like "javascript:alert(1)",
		// "data:text/plain,hi" or "mailto:foo@bar" carry no "://" but must
		// never be stored as file:// entries. A bare path can share the shape
		// ("report:2024.md"), so the error names the "./" form that resolves as
		// a path rather than only the scheme that was read.
		if scheme, _, ok := strings.Cut(trimmed, ":"); ok && isURLScheme(scheme) {
			return "", fmt.Errorf("urls/add: %q is read as the unsupported URL scheme %q; to add a path whose first segment contains a colon, prefix it with ./ (e.g. %q)", trimmed, scheme, "./"+trimmed)
		}
		if strings.Contains(trimmed, "://") {
			scheme, _, _ := strings.Cut(trimmed, "://")
			return "", fmt.Errorf("urls/add: unsupported URL scheme %q", scheme)
		}
		return canonicalFilePath(trimmed, cwd, extraRoots, raw)
	}
}

// isURLScheme reports whether s is a URI scheme per RFC 3986 §3.1
// (ALPHA *( ALPHA / DIGIT / "+" / "-" / "." )): the gate canonicalSessionURL
// uses to tell "this input names a scheme" from "this input is a bare path"
// (a Windows drive letter like "C:" also matches, and is rejected as a
// scheme rather than resolved as a path — this daemon never runs on
// Windows, and a drive-lettered path is meaningless in its scope model).
func isURLScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			continue
		}
		if i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			continue
		}
		return false
	}
	return true
}

// canonicalHTTPURL normalizes an http(s) URL: lowercase scheme+host, drop
// default ports, collapse a trailing slash on an empty path, drop the fragment.
func canonicalHTTPURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("urls/add: invalid URL %q: %w", raw, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("urls/add: unsupported URL scheme %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("urls/add: URL %q has no host", raw)
	}
	// An empty hostname with a non-empty Host (e.g. "http://:80") passes the
	// Host check above but normalizes to an unusable link: Hostname() is what
	// the canonical form is actually built from, so gate on it.
	if parsed.Hostname() == "" {
		return "", fmt.Errorf("urls/add: URL %q has no hostname", raw)
	}
	// Userinfo is never valid here: credentials would be persisted in the
	// URL list, displayed, and used as link href. Reject rather than strip,
	// so a mistyped "user@host" path is not silently rewritten.
	if parsed.User != nil {
		return "", fmt.Errorf("urls/add: URL %q must not contain credentials", raw)
	}
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	switch {
	case port != "":
		parsed.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		// IPv6 literal without a port keeps its brackets; JoinHostPort
		// with an empty port would drop them and emit a malformed host.
		parsed.Host = "[" + host + "]"
	default:
		parsed.Host = host
	}
	parsed.Scheme = scheme
	parsed.Fragment = ""
	// Collapse a trailing slash on an empty path: "https://host/" → "https://host".
	if parsed.EscapedPath() == "/" {
		parsed.Path = ""
		parsed.RawPath = ""
	}
	out := parsed.String()
	if utf8.RuneCountInString(out) > sessionURLMaxLen {
		return "", fmt.Errorf("urls/add: URL exceeds %d characters", sessionURLMaxLen)
	}
	return out, nil
}

// canonicalFilePath resolves a bare path or file-URL path against cwd and
// returns its file:/// absolute form, rejecting paths outside the session's
// served roots. Each root is checked through execenv.RootBoundary, which
// resolves symlinks before the containment comparison; the additional retained
// roots (extraRoots) are boundaries beside the working directory, never a
// widening of it. A path that reaches a root through a symlink alias is
// rebased onto that root's advertised spelling. File-URL callers pass the
// decoded path, so encoded traversal is checked against the scoped hierarchy.
// Bare-path callers pass literal filenames, including any percent signs.
func canonicalFilePath(path, cwd string, extraRoots []string, raw string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("urls/add: empty file path in %q", raw)
	}
	abs := path
	if !filepath.IsAbs(abs) {
		if cwd == "" {
			return "", fmt.Errorf("urls/add: relative path %q has no session working directory", raw)
		}
		abs = filepath.Join(cwd, abs)
	} else if cwd == "" && len(extraRoots) == 0 {
		// No scope to check against: reject an absolute path with no roots
		// fail-closed rather than accepting it unchecked.
		return "", fmt.Errorf("urls/add: absolute path %q has no session working directory", raw)
	}
	abs = filepath.Clean(abs)
	canonicalAbs, err := canonicalScopePath(abs, cwd, extraRoots)
	if err != nil {
		return "", fmt.Errorf("urls/add: path %q %w", raw, err)
	}
	abs = canonicalAbs
	// Serialize through net/url so path delimiters in filenames (#, ?, %)
	// escape instead of parsing back as a fragment, query, or escape:
	// "file://" + abs would let docs/a#b.md round-trip as path docs/a with
	// fragment b.md.
	fileURL := url.URL{Scheme: "file", Path: abs}
	out := fileURL.String()
	if utf8.RuneCountInString(out) > sessionURLMaxLen {
		return "", fmt.Errorf("urls/add: URL exceeds %d characters", sessionURLMaxLen)
	}
	return out, nil
}

var errOutsideSessionScope = errors.New("is outside the session scope")

// canonicalScopePath resolves abs against the session's served roots. A path
// already spelled under one of the roots is kept as given so clients can bind
// it; a path that reaches a root only through a symlink alias is rebased onto
// the accepting root's spelling so the hub's advertised root still contains
// it. The error is execenv.ErrUnresolvedPath when abs does not resolve and
// errOutsideSessionScope when it resolves outside every root; containment runs
// after symlink resolution, so neither a symlink nor a traversal can carry a
// path outside the roots.
func canonicalScopePath(abs, cwd string, extraRoots []string) (string, error) {
	roots := append([]string{cwd}, extraRoots...)
	type acceptingRoot struct {
		root     string
		boundary execenv.RootBoundary
	}
	var accepting []acceptingRoot
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		rb, ok := notesRootBoundary(root)
		if !ok {
			continue
		}
		if _, err := rb.ResolveUnderRoot(abs); errors.Is(err, execenv.ErrUnresolvedPath) {
			return "", execenv.ErrUnresolvedPath
		} else if err != nil {
			continue
		}
		accepting = append(accepting, acceptingRoot{root: root, boundary: rb})
	}
	if len(accepting) == 0 {
		return "", errOutsideSessionScope
	}
	for _, root := range roots {
		if strings.TrimSpace(root) != "" && pathWithinNotesScope(abs, root) {
			return abs, nil
		}
	}
	for _, accepted := range accepting {
		resolved, err := accepted.boundary.ResolveUnderRoot(abs)
		if err != nil {
			continue
		}
		realRoot, err := accepted.boundary.ResolveUnderRoot(filepath.Clean(accepted.root))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return filepath.Join(filepath.Clean(accepted.root), rel), nil
	}
	return "", errOutsideSessionScope
}

// notesRootBoundary returns the RootBoundary view of a local execution
// environment rooted at root, enforcing served-root scope independently of the
// sandbox policy for file tools and command cwd.
func notesRootBoundary(root string) (execenv.RootBoundary, bool) {
	env := execenv.NewLocalExecutionEnvironment(root)
	rb, ok := any(env).(execenv.RootBoundary)
	return rb, ok
}

// pathWithinNotesScope reports whether abs already names root or a descendant
// by its lexical spelling, which a client can bind without resolving symlinks.
func pathWithinNotesScope(abs, root string) bool {
	cleanRoot := filepath.Clean(root)
	if abs == cleanRoot {
		return true
	}
	return strings.HasPrefix(abs, cleanRoot+string(filepath.Separator))
}
