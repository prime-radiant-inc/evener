package launchconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// Resolve loads and merges every layer for the given cwd, applying the
// per-launch override on top. stateRoot is typically ~/.evener. The repo
// layer is honored only when its trust state is "trusted".
func Resolve(stateRoot, cwd string, overrides Layer) (Resolved, error) {
	return resolveFS(afero.NewOsFs(), stateRoot, cwd, overrides)
}

// ResolveTrustedOnly resolves the layers the settings probe may treat as
// user authorization: the global (user) layer, the trust-approved repo
// layer, and the per-launch overrides. The local project layer
// (<cwd>/.evener/launch.local.toml) is deliberately NOT loaded: a checkout
// controls that file, the probe runs with no session launch and no trust
// decision behind it, and its fields would reach the probe as trusted
// input — env can redirect the probe's global MCP layer into
// checkout-controlled files, and mcp_configs and mcps add MCP sources the
// probe loads as user-authored — handing the probing process's own
// credentials to whatever the checkout names, just by rendering Settings.
// A local layer carrying any of those fields is reported as a diagnostic
// so the probe can say why its list may differ from what a session
// launched in the same directory would use; the session-side Resolve
// keeps applying the layer as before.
func ResolveTrustedOnly(stateRoot, cwd string, overrides Layer) (Resolved, error) {
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		return Resolved{}, fmt.Errorf("resolve project: %w", err)
	}
	return resolveLayersFS(afero.NewOsFs(), stateRoot, cwd, project, overrides, false)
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
	var diags []Diagnostic
	g = validateAbsolutePaths(LayerGlobal, g, &diags)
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

func resolveFSWithProject(fs afero.Fs, stateRoot, cwd string, project identifier.Project, overrides Layer) (Resolved, error) {
	return resolveLayersFS(fs, stateRoot, cwd, project, overrides, true)
}

// resolveLayersFS is the shared resolution body; includeLocalLayer selects
// whether the checkout-controlled local project layer is merged (a
// session's Resolve) or excluded with a diagnostic (the settings probe's
// ResolveTrustedOnly — see its doc for the trust rationale).
func resolveLayersFS(fs afero.Fs, stateRoot, cwd string, project identifier.Project, overrides Layer, includeLocalLayer bool) (Resolved, error) {
	paths := pathsForProject(stateRoot, cwd, project)
	layers := map[LayerName]Layer{}
	var pathDiags []Diagnostic

	g, gDiags, err := loadGlobalLayerFS(fs, paths.Global)
	if err != nil {
		return Resolved{}, err
	}
	pathDiags = append(pathDiags, gDiags...)
	layers[LayerGlobal] = g

	// In-repo: load + hash + trust check.
	repoStatus, repoLayer, repoDiags := loadRepoLayerFS(fs, cwd, stateRoot, paths.Project)
	if repoStatus != nil && repoStatus.Trust == TrustTrusted {
		layers[LayerRepo] = repoLayer
	}

	var localStatus *RepoStatus
	if includeLocalLayer {
		local, localLayer, localDiags := loadLocalLayerFS(fs, paths)
		localStatus = local
		p, projectDiags := localLayer, localDiags
		if local.Trust != TrustTrusted {
			// The user's own settings for this project stay in force until they
			// approve a file that replaces them.
			var legacyDiags []Diagnostic
			p, legacyDiags, err = loadLegacyProjectLayerFS(fs, paths)
			if err != nil {
				return Resolved{}, fmt.Errorf("project: %w", err)
			}
			projectDiags = append(projectDiags, legacyDiags...)
			if local.Trust != TrustAbsent {
				layers[LayerProject] = p
				base, _ := mergeLayers(layers)
				stricter := sandboxTightening(base.Effective, localLayer)
				if stricter.Sandbox != "" {
					p.Sandbox = stricter.Sandbox
				}
				if stricter.SandboxNet != nil {
					p.SandboxNet = stricter.SandboxNet
				}
				projectDiags = append(projectDiags, Diagnostic{
					Layer: LayerProject, Field: ProjectLaunchConfigFile,
					Message: "not applied until you approve it in the project's settings; only a stricter sandbox is honored",
				})
			}
		}
		p = validateAbsolutePaths(LayerProject, p, &pathDiags)
		layers[LayerProject] = p
		pathDiags = append(pathDiags, projectDiags...)
	} else if excludedLocalLayerTouchesProbe(fs, paths) {
		repoDiags = append(repoDiags, Diagnostic{
			Layer: LayerProject,
			Field: ProjectLaunchConfigFile,
			Message: "excluded from this resolution: the settings probe treats no checkout-controlled layer as authorization, " +
				"so its env and MCP sources never reach it",
		})
	}

	layers[LayerLaunch] = overrides

	resolved, _ := mergeLayers(layers)
	resolved.Project = paths.Project
	resolved.Repo = repoStatus
	resolved.Local = localStatus
	resolved.Diagnostics = append(resolved.Diagnostics, pathDiags...)
	resolved.Diagnostics = append(resolved.Diagnostics, repoDiags...)
	return resolved, nil
}

// excludedLocalLayerTouchesProbe reports whether the project layer a session
// would consider, left out of the settings probe, carries anything the probe
// consumes.
func excludedLocalLayerTouchesProbe(fs afero.Fs, paths Paths) bool {
	status, layer, _ := loadLocalLayerFS(fs, paths)
	if status.Trust == TrustAbsent {
		// An unreadable legacy file contributes nothing to note.
		layer, _, _ = loadLegacyProjectLayerFS(fs, paths)
	}
	return localLayerTouchesProbe(layer)
}

// localLayerTouchesProbe reports whether the local project layer carries
// any field the settings probe consumes: the env that answers its
// expansions and routes its global MCP layer, and the MCP sources it would
// otherwise load as trusted files or inline specs. Only such a layer can
// change what the probe reports, so only such a layer gets an exclusion
// note.
func localLayerTouchesProbe(l Layer) bool {
	return len(l.Env) > 0 || len(l.MCPConfigs) > 0 || len(l.MCPs) > 0
}

// LoadProjectLayer reads the local project layer for editing. The canonical path
// is <cwd>/.evener/launch.local.toml, used only while approved: an editor filled
// from an unapproved file would save its values as the user's own. The old
// hub-state path remains a read-only fallback so existing project defaults
// continue to apply until the layer is saved again.
func LoadProjectLayer(paths Paths) (Layer, []Diagnostic, error) {
	fs := afero.NewOsFs()
	if status, layer, _ := loadLocalLayerFS(fs, paths); status.Trust == TrustTrusted {
		return layer, nil, nil
	}
	return loadLegacyProjectLayerFS(fs, paths)
}

// loadLegacyProjectLayerFS reads the project settings kept in the user's own
// state directory. A checkout cannot write there, so they need no approval.
func loadLegacyProjectLayerFS(fs afero.Fs, paths Paths) (Layer, []Diagnostic, error) {
	if paths.LegacyProject != "" {
		if _, err := fs.Stat(paths.LegacyProject); err == nil {
			layer, err := loadLayerFS(fs, paths.LegacyProject)
			if err != nil {
				return Layer{}, nil, err
			}
			return layer, []Diagnostic{{
				Layer:   LayerProject,
				Field:   "launch.local.toml",
				Message: fmt.Sprintf("using legacy project launch config at %s; save the project layer to migrate to %s", paths.LegacyProject, paths.ProjectFile),
			}}, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return Layer{}, nil, err
		}
	}

	return Layer{}, nil, nil
}

// assessProjectFile decodes data and fills in status: its hash, whether the
// record at metaPath approves it, and a preview while it does not. The hash comes
// from the decoded layer that is returned, so what is approved is what is used.
// On an error status holds the preview and no hash.
func assessProjectFile(fs afero.Fs, status *RepoStatus, data []byte, metaPath string, decision func(Meta) MetaTrust) (Layer, toml.MetaData, error) {
	status.Trust = TrustUntrusted
	status.Preview = previewText(data)
	layer, metadata, err := decodeProjectFile(data)
	if err != nil {
		return Layer{}, metadata, err
	}
	hash, err := hashLayer(layer, writeLayer)
	if err != nil {
		return Layer{}, metadata, err
	}
	var meta Meta
	if metaPath != "" {
		// An unreadable record approves nothing.
		meta, _ = loadMetaFS(fs, metaPath)
	}
	status.Hash = hash
	status.Trust = ComputeTrustState(hash, decision(meta))
	if status.Trust == TrustTrusted {
		status.Preview = ""
	}
	return layer, metadata, nil
}

// loadLocalLayerFS reads the project's launch.local.toml and reports whether the
// user approved it. The layer and the hash come from one read, so the content
// that is approved is the content that is used.
func loadLocalLayerFS(fs afero.Fs, paths Paths) (*RepoStatus, Layer, []Diagnostic) {
	status := &RepoStatus{Path: paths.ProjectFile, Trust: TrustAbsent}
	data, err := readProjectFile(fs, paths.ProjectFile)
	if errors.Is(err, os.ErrNotExist) {
		return status, Layer{}, nil
	}
	// A file that cannot be used has no hash, so it cannot be approved.
	unusable := func(err error) (*RepoStatus, Layer, []Diagnostic) {
		status.Trust = TrustUntrusted
		return status, Layer{}, []Diagnostic{{Layer: LayerProject, Field: ProjectLaunchConfigFile, Message: err.Error()}}
	}
	if err != nil {
		return unusable(err)
	}
	layer, _, err := assessProjectFile(fs, status, data, paths.Meta, func(m Meta) MetaTrust { return m.LocalTrust })
	if err != nil {
		return unusable(err)
	}
	return status, layer, nil
}

// UnapprovedLaunchFiles lists the launch config files in cwd that a session goes
// without because the user has not approved their current content.
func UnapprovedLaunchFiles(stateRoot, cwd string) []string {
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		return nil
	}
	fs := afero.NewOsFs()
	repo, _, _ := loadRepoLayerFS(fs, cwd, stateRoot, paths.Project)
	local, _, _ := loadLocalLayerFS(fs, paths)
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

// sandboxTightening is what an unapproved layer still contributes: a sandbox
// mode at least as confining as the one already in effect, and turning sandbox
// network off. Ignoring the file outright would start a session with more
// access than its author asked for.
func sandboxTightening(base, unapproved Layer) Layer {
	var out Layer
	if want, err := sandbox.ParseMode(unapproved.Sandbox); err == nil {
		have := sandbox.ModeOff
		known := true
		if !SandboxIsOff(base.Sandbox) {
			have, err = sandbox.ParseMode(base.Sandbox)
			known = err == nil
		}
		if known && want != have && want.AtLeastAsConfining(have) {
			out.Sandbox = unapproved.Sandbox
		}
	}
	if unapproved.SandboxNet != nil && !*unapproved.SandboxNet {
		out.SandboxNet = unapproved.SandboxNet
	}
	return out
}

func loadRepoLayer(cwd, stateRoot string) (*RepoStatus, Layer, []Diagnostic) {
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		return &RepoStatus{Path: filepath.Join(cwd, ".evener", "launch.toml"), Trust: TrustUntrusted}, Layer{}, []Diagnostic{{Layer: LayerRepo, Field: RepoLaunchConfigFile, Message: err.Error()}}
	}
	return loadRepoLayerFS(afero.NewOsFs(), cwd, stateRoot, project)
}

func loadRepoLayerFS(fs afero.Fs, cwd, stateRoot string, project identifier.Project) (*RepoStatus, Layer, []Diagnostic) {
	repoPath := filepath.Join(cwd, ".evener", "launch.toml")
	data, err := readProjectFile(fs, repoPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &RepoStatus{Path: repoPath, Trust: TrustAbsent}, Layer{}, nil
		}
		return &RepoStatus{Path: repoPath, Trust: TrustAbsent}, Layer{}, []Diagnostic{{
			Layer: LayerRepo, Field: RepoLaunchConfigFile,
			Message: fmt.Sprintf("read: %v", err),
		}}
	}
	status := &RepoStatus{Path: repoPath}
	metaPath := pathsForProject(stateRoot, cwd, project).Meta
	layer, metadata, err := assessProjectFile(fs, status, data, metaPath, func(m Meta) MetaTrust { return m.Trust })
	if err != nil {
		return status, Layer{}, []Diagnostic{{Layer: LayerRepo, Field: RepoLaunchConfigFile, Message: err.Error()}}
	}
	if status.Trust != TrustTrusted {
		return status, Layer{}, nil
	}
	trusted, diags := trustedRepoLayer(cwd, layer, metadata)
	return status, trusted, diags
}

func trustedRepoLayer(repoRoot string, layer Layer, metadata toml.MetaData) (Layer, []Diagnostic) {
	var diags []Diagnostic
	for _, key := range metadata.Undecoded() {
		if key.String() == "enabled_plugins" {
			diags = append(diags, Diagnostic{Layer: LayerRepo, Field: "enabled_plugins", Message: "enabled_plugins is per-launch only"})
			break
		}
	}
	// The field is intentionally not persisted even if a custom decoder supplies it.
	layer.EnabledPlugins = nil
	validated, pathDiags := validateAndExpandRepoLayer(repoRoot, layer)
	return validated, append(diags, pathDiags...)
}

// validateAndExpandRepoLayer rejects path entries that escape the repo
// root and expands every remaining path to an absolute path anchored on
// repoRoot. Returns the cleaned layer plus diagnostics for rejected
// entries.
func validateAndExpandRepoLayer(repoRoot string, in Layer) (Layer, []Diagnostic) {
	var diags []Diagnostic
	expand := func(field string, vals []string) []string {
		out := make([]string, 0, len(vals))
		for _, v := range vals {
			if err := ValidateRepoRelativePath(repoRoot, v); err != nil {
				diags = append(diags, Diagnostic{Layer: LayerRepo, Field: field, Message: err.Error()})
				continue
			}
			out = append(out, filepath.Clean(filepath.Join(repoRoot, v)))
		}
		return out
	}
	expandOne := func(field, value string) string {
		if value == "" {
			return ""
		}
		if err := ValidateRepoRelativePath(repoRoot, value); err != nil {
			diags = append(diags, Diagnostic{Layer: LayerRepo, Field: field, Message: err.Error()})
			return ""
		}
		return filepath.Clean(filepath.Join(repoRoot, value))
	}
	in.SkillsDirs = expand("skills_dirs", in.SkillsDirs)
	in.PluginDirs = expand("plugin_dirs", in.PluginDirs)
	in.MCPConfigs = expand("mcp_configs", in.MCPConfigs)
	in.SystemPromptFile = expandOne("system_prompt_file", in.SystemPromptFile)
	in.SystemPromptAppendFile = expandOne("system_prompt_append_file", in.SystemPromptAppendFile)
	in.SystemPromptAppend = expand("system_prompt_append", in.SystemPromptAppend)
	in.TraceFile = expandOne("trace_file", in.TraceFile)
	in.CPUProfile = expandOne("cpu_profile", in.CPUProfile)
	in.ExportATIFPath = expandOne("export_atif_path", in.ExportATIFPath)
	return in, diags
}

// validateAbsolutePaths rejects relative paths at the global/project
// layers, dropping rejected entries with a diagnostic.
func validateAbsolutePaths(layer LayerName, in Layer, diags *[]Diagnostic) Layer {
	check := func(field string, vals []string) []string {
		out := make([]string, 0, len(vals))
		for _, v := range vals {
			if err := ValidateAbsolutePath(v); err != nil {
				if diags != nil {
					*diags = append(*diags, Diagnostic{Layer: layer, Field: field, Message: err.Error()})
				}
				continue
			}
			out = append(out, v)
		}
		return out
	}
	checkOne := func(field, value string) string {
		if value == "" {
			return ""
		}
		if err := ValidateAbsolutePath(value); err != nil {
			if diags != nil {
				*diags = append(*diags, Diagnostic{Layer: layer, Field: field, Message: err.Error()})
			}
			return ""
		}
		return value
	}
	in.SkillsDirs = check("skills_dirs", in.SkillsDirs)
	in.PluginDirs = check("plugin_dirs", in.PluginDirs)
	in.MCPConfigs = check("mcp_configs", in.MCPConfigs)
	in.SystemPromptFile = checkOne("system_prompt_file", in.SystemPromptFile)
	in.SystemPromptAppendFile = checkOne("system_prompt_append_file", in.SystemPromptAppendFile)
	in.SystemPromptAppend = check("system_prompt_append", in.SystemPromptAppend)
	in.TraceFile = checkOne("trace_file", in.TraceFile)
	in.CPUProfile = checkOne("cpu_profile", in.CPUProfile)
	in.ExportATIFPath = checkOne("export_atif_path", in.ExportATIFPath)
	return in
}
