package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var (
	sourceLstat       = os.Lstat
	sourceRemoveAll   = os.RemoveAll
	sourceGitClone    = gitClone
	sourceGitHeadSHA  = gitHeadSHA
	sourceSparseClone = gitSparseClone
	sourcePathTree    = gitPathTree
)

type SourceKind string

const (
	SourceDirectory SourceKind = "directory"
	SourceGitHub    SourceKind = "github"
	SourceURL       SourceKind = "url"
	SourceGitSubdir SourceKind = "git-subdir"
)

// HasRemote reports whether the kind names a git remote. A directory source is
// read in place and has none.
func (k SourceKind) HasRemote() bool {
	return k != SourceDirectory
}

// Source is a marketplace-container or plugin source. Field meaning depends on
// Kind: Repo (github), URL (url/git-subdir), Path (directory local path, or
// git-subdir subdirectory, or the bare-string relative path). Rel marks the
// Claude "./subdir" bare-string plugin-source form (relative to marketplace root).
type Source struct {
	Kind SourceKind
	Repo string
	URL  string
	Path string
	Ref  string
	Sha  string
	Rel  bool
}

// sourceJSON is the on-disk object shape.
type sourceJSON struct {
	Source string `json:"source"`
	Repo   string `json:"repo,omitempty"`
	URL    string `json:"url,omitempty"`
	Path   string `json:"path,omitempty"`
	Ref    string `json:"ref,omitempty"`
	Sha    string `json:"sha,omitempty"`
	Rel    bool   `json:"rel,omitempty"`
}

func (s *Source) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' { // bare string form: "./subdir"
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		*s = Source{Kind: SourceDirectory, Path: str, Rel: true}
		return nil
	}
	var j sourceJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	kind := SourceKind(j.Source)
	switch kind {
	case SourceDirectory, SourceGitHub, SourceURL, SourceGitSubdir:
	default:
		return fmt.Errorf("unknown plugin source type %q", j.Source)
	}
	*s = Source{Kind: kind, Repo: j.Repo, URL: j.URL, Path: j.Path, Ref: j.Ref, Sha: j.Sha, Rel: j.Rel}
	return nil
}

func (s Source) MarshalJSON() ([]byte, error) {
	return json.Marshal(sourceJSON{
		Source: string(s.Kind), Repo: s.Repo, URL: s.URL, Path: s.Path, Ref: s.Ref, Sha: s.Sha, Rel: s.Rel,
	})
}

// gitRemoteURL is the clone URL of a git-backed source (github, url or
// git-subdir), or "" for a directory or relative source, which has no remote.
func gitRemoteURL(src Source) string {
	switch {
	case src.Rel || src.Kind == SourceDirectory:
		return ""
	case src.Kind == SourceGitHub:
		return "https://github.com/" + src.Repo + ".git"
	default:
		return src.URL
	}
}

// fetchPluginSource materializes a plugin's source into destDir. It returns the
// resolved commit sha: for a relative source, the id of the tree the
// marketplace clone holds at the plugin's folder (gitPathTree), so an Upgrade
// after a refresh copies the folder again exactly when its contents changed.
// repository is the root of that clone, and a relative path is resolved there.
// The caller has already checked the source with resolveCatalogSource.
func fetchPluginSource(ctx context.Context, src Source, repository, destDir string) (string, error) {
	switch {
	case src.Rel:
		sha, err := sourcePathTree(ctx, repository, src.Path)
		if err != nil {
			return "", err
		}
		if err := copyTree(repository, filepath.Join(repository, src.Path), destDir); err != nil {
			return "", err
		}
		return sha, nil
	case src.Kind == SourceGitHub || src.Kind == SourceURL:
		if err := sourceGitClone(ctx, gitRemoteURL(src), destDir, src.Ref, src.Sha); err != nil {
			return "", err
		}
		sha, err := sourceGitHeadSHA(ctx, destDir)
		if err != nil {
			return "", err
		}
		// The clone lives in private staging. Its work tree is what gets
		// published, so the Git directory is removed once the commit is known.
		if err := removeGitMetadata(destDir); err != nil {
			return "", err
		}
		return sha, nil
	case src.Kind == SourceGitSubdir:
		clone := destDir + ".clone"
		defer func() { _ = sourceRemoveAll(clone) }()
		if err := sourceSparseClone(ctx, gitRemoteURL(src), clone, src.Path, src.Ref, src.Sha); err != nil {
			return "", err
		}
		if err := copyTree(clone, filepath.Join(clone, src.Path), destDir); err != nil {
			return "", err
		}
		return sourceGitHeadSHA(ctx, clone)
	default:
		return "", fmt.Errorf("unsupported plugin source %q", src.Kind)
	}
}

// resolveCatalogSource checks a catalog plugin source against the marketplace
// that declared it and returns the directory to serve in place, or "" when the
// source must be fetched. A directory marketplace is a catalog the user keeps
// on this machine, so its relative and absolute directory entries are served
// in place wherever they point. Every other relative path, and every
// git-subdir path, is copied out of a clone and must stay inside it and out of
// its Git metadata; a fetched catalog cannot select local directories. The path
// is relative to the clone's root and is checked as it is joined to it, so "" is
// that root and a leading slash starts there.
func resolveCatalogSource(ref MarketplaceRef, src Source) (string, error) {
	local := ref.Source.Kind == SourceDirectory
	if (src.Kind == SourceGitSubdir || (src.Rel && !local)) && (!filepath.IsLocal(filepath.Join(".", src.Path)) || hasGitComponent(src.Path)) {
		return "", fmt.Errorf("plugin source path %q leaves its repository", src.Path)
	}
	if local {
		switch {
		case src.Rel:
			return filepath.Join(ref.InstallLocation, src.Path), nil
		case src.Kind == SourceDirectory:
			return src.Path, nil
		}
	}
	if src.Kind == SourceDirectory && !src.Rel {
		return "", fmt.Errorf("plugin source directory %q is honored only from a directory marketplace", src.Path)
	}
	return "", nil
}

// looksLikeGitAdministration recognizes a normal, bare, or separate Git
// directory by its HEAD and config files and objects directory, not by its
// name. A linked worktree's administrative directory has HEAD but no objects or
// config; its enclosing .git directory supplies the markers.
func looksLikeGitAdministration(dir string) bool {
	head, err := readPrefix(filepath.Join(dir, "HEAD"), 4<<10)
	if err != nil {
		return false
	}
	headText := strings.TrimSpace(string(head))
	if !strings.HasPrefix(headText, "ref: refs/") && !isHexObjectID(headText) {
		return false
	}
	config, err := readPrefix(filepath.Join(dir, "config"), 64<<10)
	if err != nil || !strings.Contains(string(config), "[core]") {
		return false
	}
	objects, err := os.Stat(filepath.Join(dir, "objects"))
	if err != nil || !objects.IsDir() {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(dir, "objects"))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Name() == "info" || entry.Name() == "pack" || isHexPair(entry.Name()) {
			return true
		}
	}
	return false
}

// readPrefix reads at most limit bytes from path. The open is non-blocking and
// lands on the descriptor's own mode, so a FIFO named HEAD or config in a
// candidate source declines the probe instead of parking source selection on
// the open (#4847).
func readPrefix(path string, limit int64) ([]byte, error) {
	file, err := openRegularNoBlock(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(io.LimitReader(file, limit))
}

// maxMetadataFileBytes bounds each small plugin metadata file read: a
// marketplace catalog, a plugin.json, a package.json. These are small JSON
// documents, and the bound keeps a hostile or corrupted source from being
// pulled into memory whole.
const maxMetadataFileBytes = 8 << 20

// readMetadataFile reads one metadata file whole through readPrefix, so a FIFO
// substituted for it fails instead of parking the caller, and refuses anything
// larger than maxMetadataFileBytes (#4847).
func readMetadataFile(path string) ([]byte, error) {
	data, err := readPrefix(path, maxMetadataFileBytes+1)
	if err != nil {
		return nil, err
	}
	if len(data) > maxMetadataFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), maxMetadataFileBytes)
	}
	return data, nil
}

func isHexObjectID(text string) bool {
	if len(text) != 40 && len(text) != 64 {
		return false
	}
	for _, r := range text {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

func isHexPair(name string) bool {
	if len(name) != 2 {
		return false
	}
	for _, r := range name {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// copyTree recursively copies src, a real directory inside the repository root,
// to dst, creating directories as needed and overwriting existing files. A
// symlink that resolves to a regular file inside root, outside its Git
// metadata, is copied as that file's bytes; every other symlink is recreated
// with its own target, and auditPluginContent then drops any that does not
// resolve inside the copy. An entry that lands on a directory or link already
// in dst is a name collision and fails the copy. Every entry named .git is
// skipped. A named pipe or other non-regular entry fails the copy rather than
// blocking on its open.
func copyTree(root, src, dst string) error {
	info, err := sourceLstat(src)
	if err != nil {
		return err
	}
	if _, contained := resolveInside(root, src); !contained {
		return fmt.Errorf("plugin source %q leaves its repository", src)
	}
	if !info.IsDir() {
		return fmt.Errorf("source %q is not a directory", src)
	}
	return filepath.Walk(src, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path != src && isGitName(fi.Name()) {
			if fi.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if fi.IsDir() {
			if path == src {
				return os.MkdirAll(target, 0o755)
			}
			// A directory below the root already existing is a name
			// collision, not a no-op: a case-insensitive destination may have
			// equated it with a directory link copied before it, and MkdirAll
			// would follow that link and write the children outside dst.
			return os.Mkdir(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		// A link already at a file's place is the same collision. Opening the
		// file would follow it, and a copied link's relative target can name
		// a file outside dst once it resolves from the destination.
		if existing, lstatErr := os.Lstat(target); lstatErr == nil && existing.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("plugin source entry %q collides with a copied link", rel)
		}
		opened := path
		if fi.Mode()&os.ModeSymlink != 0 {
			resolved, contained := resolveInside(root, path)
			if !contained {
				return copyLink(path, target)
			}
			if linked, statErr := os.Stat(resolved); statErr != nil || !linked.Mode().IsRegular() {
				return copyLink(path, target)
			}
			opened = resolved
		}
		in, err := openRegularNoBlock(opened)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		return copyOpenedFile(in, target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fi.Mode().Perm())
	})
}

// copyLink recreates the source link at path as a link with the same target
// at dst. The directory behind a directory link is neither walked nor
// duplicated, and a relative target resolves from the link's place in the
// copy.
func copyLink(path, dst string) error {
	text, err := os.Readlink(path)
	if err != nil {
		return err
	}
	return os.Symlink(text, dst)
}

// hasGitComponent reports whether any path component names .git, in any case.
func hasGitComponent(path string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(path), "/"), isGitName)
}

// removeGitMetadata removes a work tree's .git entry without following a
// symlink. A link is unlinked, a file removed, and a directory removed whole;
// the target of an external link is never touched.
func removeGitMetadata(dir string) error {
	path := filepath.Join(dir, ".git")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return os.RemoveAll(path)
	}
	return os.Remove(path)
}
