package launchconfig

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/spf13/afero"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// Resolve loads and merges every layer for the given cwd, applying the
// per-launch override on top. stateRoot is typically ~/.evener. The two
// files in <cwd>/.evener, launch.toml and launch.local.toml, are each honored
// only when their trust state is "trusted".
func Resolve(stateRoot, cwd string, overrides Layer) (Resolved, error) {
	return resolveFS(afero.NewOsFs(), stateRoot, cwd, overrides)
}

// errProjectSettingsUnusable means the project settings kept in the user's own
// state directory cannot be read.
var errProjectSettingsUnusable = errors.New("project settings unusable")

// ResolveForMCPListing resolves the layers a session in cwd would use, to list MCP
// servers rather than to start one. Resolve stops at an unusable project settings
// file in the user's state directory, because a session must not run without a
// sandbox the user chose there. A list goes on without that file and carries a
// diagnostic naming it. Deleting one server's credentials needs Resolve: the
// unusable file could hold the declaration that decides which server a name means.
func ResolveForMCPListing(stateRoot, cwd string) (Resolved, error) {
	resolved, err := Resolve(stateRoot, cwd, Layer{})
	if errors.Is(err, errProjectSettingsUnusable) {
		return resolved, nil
	}
	return resolved, err
}

// ResolveWithProject resolves filesystem layers from cwd while using project
// for project-scoped legacy state and metadata. It is used when cwd is a
// disposable existing probe directory for a path that has not been created.
func ResolveWithProject(stateRoot, cwd string, project identifier.Project, overrides Layer) (Resolved, error) {
	return resolveFSWithProject(afero.NewOsFs(), stateRoot, cwd, project, overrides)
}

// ResolveUserOnly resolves the layers that exist before a launch directory is
// chosen: the global (user) layer plus the per-launch overrides. Repo and
// project layers are unknowable without a directory, so this answers "what
// applies everywhere" — once a directory exists, the full Resolve supersedes
// it.
func ResolveUserOnly(stateRoot string, overrides Layer) (Resolved, error) {
	return resolveUserOnlyFS(afero.NewOsFs(), stateRoot, overrides)
}

// loadGlobalLayerFS reads and validates the global layer, the one step shared
// by a full directory resolution and the user-only preview before one exists.
func loadGlobalLayerFS(fs afero.Fs, globalPath string) (Layer, []Diagnostic, error) {
	if globalPath == "" {
		// No user config root resolved: there is no global layer to read.
		return Layer{}, nil, nil
	}
	g, err := loadLayerFS(fs, globalPath)
	if err != nil {
		return Layer{}, nil, fmt.Errorf("global: %w", err)
	}
	g, diags := resolvePaths(LayerGlobal, g, absolutePath)
	return g, diags, nil
}

func resolveUserOnlyFS(fs afero.Fs, stateRoot string, overrides Layer) (Resolved, error) {
	g, pathDiags, err := loadGlobalLayerFS(fs, userdirs.Subdir(stateRoot, "launch.toml"))
	if err != nil {
		return Resolved{}, err
	}
	resolved, _ := mergeLayers(map[LayerName]Layer{
		LayerGlobal: g,
		LayerLaunch: overrides,
	})
	resolved.Diagnostics = append(resolved.Diagnostics, pathDiags...)
	return resolved, nil
}

func resolveFS(fs afero.Fs, stateRoot, cwd string, overrides Layer) (Resolved, error) {
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		return Resolved{}, fmt.Errorf("resolve project: %w", err)
	}
	return resolveFSWithProject(fs, stateRoot, cwd, project, overrides)
}

// resolveFSWithProject still returns what the other layers resolve to when its
// error is errProjectSettingsUnusable.
func resolveFSWithProject(fs afero.Fs, stateRoot, cwd string, project identifier.Project, overrides Layer) (Resolved, error) {
	paths := pathsForProject(stateRoot, cwd, project)
	layers := map[LayerName]Layer{}

	global, diags, err := loadGlobalLayerFS(fs, paths.Global)
	if err != nil {
		return Resolved{}, err
	}
	layers[LayerGlobal] = global

	// namedMCP are the MCP config files the project's launch files name, and
	// userMCP those the user's own settings and flags name.
	var namedMCP []string
	userMCP := slices.Concat(global.MCPConfigs, overrides.MCPConfigs)
	inRepo := func(path string) (string, error) { return repoFilePath(fs, cwd, path) }
	inProject := func(path string) (string, error) { return projectFilePath(fs, cwd, path) }

	repoStatus, repo, repoDiags := loadRepoFileFS(fs, paths)
	diags = append(diags, repoDiags...)
	var rawRepoMCP []string
	if repoStatus.Trust == TrustTrusted {
		rawRepoMCP = slices.Clone(repo.MCPConfigs)
		repo, repoDiags = resolvePaths(LayerRepo, repo, inRepo)
		diags = append(diags, repoDiags...)
		if repo.WorktreeDir != "" {
			wtRoot := cmp.Or(project.CanonicalPath, cwd)
			if err := validateRepoWorktreeDir(fs, wtRoot, repo.WorktreeDir); err != nil {
				diags = append(diags, Diagnostic{Layer: LayerRepo, Field: "worktree_dir", Message: err.Error()})
				repo.WorktreeDir = ""
			}
		}
		layers[LayerRepo] = repo
		namedMCP = append(namedMCP, repo.MCPConfigs...)
	}

	localStatus, local, localDiags := loadLocalFileFS(fs, paths)
	diags = append(diags, localDiags...)
	resolveLocalPath := inProject
	var unusable error
	if localStatus.Trust != TrustTrusted {
		// The user's own settings for this project stay in force until they
		// approve a file that replaces them.
		local, localDiags, unusable = loadLegacyProjectLayerFS(fs, paths)
		diags = append(diags, localDiags...)
		resolveLocalPath = absolutePath
	}
	local, localDiags = resolvePaths(LayerProject, local, resolveLocalPath)
	diags = append(diags, localDiags...)
	layers[LayerProject] = local
	if localStatus.Trust == TrustTrusted {
		namedMCP = append(namedMCP, local.MCPConfigs...)
	} else {
		userMCP = append(userMCP, local.MCPConfigs...)
	}

	layers[LayerLaunch] = overrides

	resolved, _ := mergeLayers(layers)
	resolved.Project = paths.Project
	resolved.Repo = repoStatus
	resolved.Local = localStatus
	// A file the user also named is theirs; every other file named by a project
	// launch file requires project MCP content approval regardless of location.
	namedMCP = slices.DeleteFunc(namedMCP, func(path string) bool { return slices.Contains(userMCP, path) })
	if len(namedMCP) > 0 {
		resolved.ProjectMCPConfigs = namedMCP
	}
	var refusedRepoMCP []string
	for _, raw := range rawRepoMCP {
		candidate := raw
		if candidate == "" || candidate == "~" || strings.HasPrefix(candidate, "~/") {
			continue
		}
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Clean(filepath.Join(cwd, candidate))
		}
		if slices.Contains(userMCP, candidate) || slices.Contains(repo.MCPConfigs, candidate) || slices.Contains(namedMCP, candidate) || slices.Contains(refusedRepoMCP, candidate) {
			continue
		}
		refusedRepoMCP = append(refusedRepoMCP, candidate)
	}
	if len(refusedRepoMCP) > 0 {
		resolved.RefusedRepoMCPConfigs = refusedRepoMCP
	}
	resolved.Diagnostics = append(resolved.Diagnostics, diags...)
	return resolved, unusable
}

// LoadProjectLayer reads the local project layer for editing. The canonical path
// is <cwd>/.evener/launch.local.toml, used only while approved: an editor filled
// from an unapproved file would save its values as the user's own. The old
// hub-state path remains a read-only fallback so existing project defaults
// continue to apply until the layer is saved again. An unusable one is an error,
// so an editor does not offer an empty layer to save in its place.
func LoadProjectLayer(paths Paths) (Layer, error) {
	fs := afero.NewOsFs()
	if status, layer, _ := loadLocalFileFS(fs, paths); status.Trust == TrustTrusted {
		return layer, nil
	}
	layer, _, err := loadLegacyProjectLayerFS(fs, paths)
	return layer, err
}

// loadLegacyProjectLayerFS reads the project settings kept in the user's own
// state directory. A checkout cannot write there, so they need no approval. A
// file that cannot be used yields errProjectSettingsUnusable and a diagnostic.
func loadLegacyProjectLayerFS(fs afero.Fs, paths Paths) (Layer, []Diagnostic, error) {
	if paths.LegacyProject == "" {
		return Layer{}, nil, nil
	}
	_, err := fs.Stat(paths.LegacyProject)
	if errors.Is(err, os.ErrNotExist) {
		return Layer{}, nil, nil
	}
	var layer Layer
	if err == nil {
		layer, err = loadLayerFS(fs, paths.LegacyProject)
	}
	if err != nil {
		diags := []Diagnostic{{Layer: LayerProject, Field: legacyProjectLaunchFile, Message: "not applied: " + err.Error()}}
		return Layer{}, diags, fmt.Errorf("%w: %w", errProjectSettingsUnusable, err)
	}
	return layer, []Diagnostic{{
		Layer:   LayerProject,
		Field:   "launch.local.toml",
		Message: fmt.Sprintf("using legacy project launch config at %s; save the project layer to migrate to %s", paths.LegacyProject, paths.ProjectFile),
	}}, nil
}

// loadRepoFileFS reads the project's launch.toml.
func loadRepoFileFS(fs afero.Fs, paths Paths) (*RepoStatus, Layer, []Diagnostic) {
	return loadProjectFileFS(fs, LayerRepo, RepoLaunchConfigFile, paths.Repo, paths.Meta, func(m Meta) MetaTrust { return m.Trust })
}

// loadLocalFileFS reads the project's launch.local.toml.
func loadLocalFileFS(fs afero.Fs, paths Paths) (*RepoStatus, Layer, []Diagnostic) {
	return loadProjectFileFS(fs, LayerProject, ProjectLaunchConfigFile, paths.ProjectFile, paths.Meta, func(m Meta) MetaTrust { return m.LocalTrust })
}

// loadProjectFileFS reads one launch config file from a project directory. The
// returned layer is empty unless the record at metaPath approves the file's
// current content. The layer and the hash come from one read, so the content
// that is approved is the content that is used. A file that cannot be used has
// no hash, so it cannot be approved.
func loadProjectFileFS(fs afero.Fs, name LayerName, field, path, metaPath string, decision func(Meta) MetaTrust) (*RepoStatus, Layer, []Diagnostic) {
	status := &RepoStatus{Path: path, Trust: TrustAbsent}
	note := func(message string) []Diagnostic {
		return []Diagnostic{{Layer: name, Field: field, Message: message}}
	}
	data, err := readProjectFile(fs, path)
	if errors.Is(err, os.ErrNotExist) {
		return status, Layer{}, nil
	}
	status.Trust = TrustUntrusted
	status.AffectsMCP = true
	if err != nil {
		return status, Layer{}, note(err.Error())
	}
	status.Preview = previewText(data)
	layer, metadata, err := decodeProjectFile(data)
	if err != nil {
		return status, Layer{}, note(err.Error())
	}
	status.AffectsMCP = len(layer.Env) > 0 || len(layer.MCPConfigs) > 0 || len(layer.MCPs) > 0 || len(layer.PluginDirs) > 0
	hash, err := hashLayer(layer, writeLayer)
	if err != nil {
		return status, Layer{}, note(err.Error())
	}
	var meta Meta
	if metaPath != "" {
		// An unreadable record approves nothing.
		meta, _ = loadMetaFS(fs, metaPath)
	}
	status.Hash = hash
	status.Trust = ComputeTrustState(hash, decision(meta))
	switch status.Trust {
	case TrustTrusted:
	case TrustRejected:
		return status, Layer{}, nil
	default:
		return status, Layer{}, note("not applied until you approve it in the project's settings")
	}
	status.Preview = ""
	var diags []Diagnostic
	for _, key := range metadata.Undecoded() {
		if key.String() == "enabled_plugins" {
			diags = append(diags, Diagnostic{Layer: name, Field: "enabled_plugins", Message: "enabled_plugins is per-launch only"})
			break
		}
	}
	return status, layer, diags
}

// UnapprovedLaunchFiles lists the launch config files in cwd that a session goes
// without because the user has not approved their current content.
func UnapprovedLaunchFiles(stateRoot, cwd string) []string {
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		return nil
	}
	fs := afero.NewOsFs()
	repo, _, _ := loadRepoFileFS(fs, paths)
	local, _, _ := loadLocalFileFS(fs, paths)
	var out []string
	for _, status := range []*RepoStatus{repo, local} {
		if status.Trust == TrustUntrusted || status.Trust == TrustChanged {
			out = append(out, status.Path)
		}
	}
	return out
}

// previewText is a file's text for the user to review. Control and invisible
// formatting characters are replaced, so a file cannot use them to hide or
// reorder what the user is asked to approve.
func previewText(data []byte) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return unicode.ReplacementChar
		}
		return r
	}, strings.ReplaceAll(string(data), "\r\n", "\n"))
}

// absolutePath accepts only an absolute path, unchanged.
func absolutePath(path string) (string, error) {
	return path, ValidateAbsolutePath(path)
}

// repoFilePath resolves a path named by <dir>/.evener/launch.toml. Every path
// in the shared repository file must be relative to dir and stay inside dir
// both lexically and after following any symlinks along existing components.
func repoFilePath(fs afero.Fs, dir, path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		return "", fmt.Errorf("home-relative path not supported: %q", path)
	}
	if err := ValidateRepoRelativePath(dir, path); err != nil {
		return "", err
	}
	joined := filepath.Clean(filepath.Join(dir, path))
	if err := validateNoRepoSymlinkEscape(fs, dir, joined, path); err != nil {
		return "", err
	}
	return joined, nil
}

// validateRepoWorktreeDir checks a worktree_dir declared in .evener/launch.toml
// while leaving its relative spelling intact so main-checkout worktree creation
// keeps its relative semantics.
func validateRepoWorktreeDir(fs afero.Fs, root, dir string) error {
	if filepath.Clean(dir) == "." {
		return fmt.Errorf("subpath required: %q", dir)
	}
	_, err := repoFilePath(fs, root, dir)
	return err
}

// validateNoRepoSymlinkEscape walks each component from dir to joined on the OS
// filesystem in traversal order and rejects any symlink whose resolution (or
// intermediate hop) leaves canonical dir.
func validateNoRepoSymlinkEscape(fs afero.Fs, dir, joined, rawPath string) error {
	if _, ok := fs.(*afero.OsFs); !ok {
		return nil
	}
	canonDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("path resolution: %w", err)
	}
	rel, err := filepath.Rel(dir, joined)
	if err != nil {
		return fmt.Errorf("path resolution: %w", err)
	}
	if rel == "." {
		return nil
	}
	hops := 0
	resolved, err := resolveContainedInRepo(canonDir, canonDir, rel, true, &hops)
	if err != nil || !identifier.PathUnder(resolved, canonDir) {
		return fmt.Errorf("path escapes repo: %q", rawPath)
	}
	return nil
}

const maxRepoSymlinkHops = 64

func resolveContainedInRepo(canonDir, cur, raw string, entered bool, hops *int) (string, error) {
	missing := false
	for comp := range strings.SplitSeq(filepath.ToSlash(filepath.FromSlash(raw)), "/") {
		if cur == canonDir {
			entered = true
		}
		switch comp {
		case "", ".":
			continue
		case "..":
			if missing {
				return "", errors.New("parent traversal after missing component")
			}
			cur = filepath.Dir(cur)
			if entered && !identifier.PathUnder(cur, canonDir) {
				return "", errors.New("escapes repo")
			}
			if !entered && !identifier.PathUnder(canonDir, cur) {
				return "", errors.New("escapes repo")
			}
			continue
		}
		next := filepath.Join(cur, comp)
		if entered && !identifier.PathUnder(next, canonDir) {
			return "", errors.New("escapes repo")
		}
		if missing {
			cur = next
			continue
		}
		info, err := os.Lstat(next)
		if errors.Is(err, os.ErrNotExist) {
			if !entered {
				return "", errors.New("escapes repo")
			}
			missing = true
			cur = next
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			*hops++
			if *hops > maxRepoSymlinkHops {
				return "", errors.New("too many symlinks")
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			base := filepath.Dir(next)
			subEntered := entered
			if filepath.IsAbs(target) {
				vol := filepath.VolumeName(target)
				base = vol + string(filepath.Separator)
				target = strings.TrimPrefix(filepath.FromSlash(target), vol)
				subEntered = false
			}
			resolved, err := resolveContainedInRepo(canonDir, base, target, subEntered, hops)
			if err != nil {
				return "", err
			}
			if entered {
				if !identifier.PathUnder(resolved, canonDir) {
					return "", errors.New("escapes repo")
				}
			} else if identifier.PathUnder(resolved, canonDir) {
				entered = true
			} else if !identifier.PathUnder(canonDir, resolved) {
				return "", errors.New("escapes repo")
			}
			cur = resolved
			continue
		}
		if !entered {
			if identifier.PathUnder(next, canonDir) {
				entered = true
			} else if !identifier.PathUnder(canonDir, next) {
				return "", errors.New("escapes repo")
			}
		}
		cur = next
	}
	if entered && !identifier.PathUnder(cur, canonDir) {
		return "", errors.New("escapes repo")
	}
	if !entered && !identifier.PathUnder(canonDir, cur) {
		return "", errors.New("escapes repo")
	}
	return cur, nil
}

// projectFilePath resolves a path named by <dir>/.evener/launch.local.toml. An
// absolute path (such as one saved from Project settings) is used unchanged; a
// relative one follows the same repository containment rules as launch.toml.
func projectFilePath(fs afero.Fs, dir, path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	return repoFilePath(fs, dir, path)
}

// resolvePaths passes every path in the layer through resolve, dropping each
// refused entry with a diagnostic.
func resolvePaths(name LayerName, in Layer, resolve func(string) (string, error)) (Layer, []Diagnostic) {
	var diags []Diagnostic
	list := func(field string, vals []string) []string {
		out := make([]string, 0, len(vals))
		for _, v := range vals {
			path, err := resolve(v)
			if err != nil {
				diags = append(diags, Diagnostic{Layer: name, Field: field, Message: err.Error()})
				continue
			}
			out = append(out, path)
		}
		return out
	}
	one := func(field, value string) string {
		if value == "" {
			return ""
		}
		if kept := list(field, []string{value}); len(kept) > 0 {
			return kept[0]
		}
		return ""
	}
	in.SkillsDirs = list("skills_dirs", in.SkillsDirs)
	in.PluginDirs = list("plugin_dirs", in.PluginDirs)
	in.MCPConfigs = list("mcp_configs", in.MCPConfigs)
	in.SystemPromptFile = one("system_prompt_file", in.SystemPromptFile)
	in.SystemPromptAppendFile = one("system_prompt_append_file", in.SystemPromptAppendFile)
	in.SystemPromptAppend = list("system_prompt_append", in.SystemPromptAppend)
	in.TraceFile = one("trace_file", in.TraceFile)
	in.CPUProfile = one("cpu_profile", in.CPUProfile)
	in.ExportATIFPath = one("export_atif_path", in.ExportATIFPath)
	return in, diags
}
