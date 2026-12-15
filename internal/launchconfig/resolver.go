package launchconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
	"github.com/spf13/afero"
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
// launched in the same directory would use: the session-side Resolve
// excludes the same env and MCP fields but keeps applying the layer's
// other project defaults.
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

	if includeLocalLayer {
		p, projectDiags, err := loadProjectLayerFS(fs, paths)
		if err != nil {
			return Resolved{}, fmt.Errorf("project: %w", err)
		}
		p, excludedDiags := excludeLocalProjectFields(p)
		p = validateAbsolutePaths(LayerProject, p, &pathDiags)
		layers[LayerProject] = p
		pathDiags = append(pathDiags, excludedDiags...)
		pathDiags = append(pathDiags, projectDiags...)
	} else if local, _, err := loadProjectLayerFS(fs, paths); err == nil && localLayerTouchesProbe(local) {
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
	resolved.Diagnostics = append(resolved.Diagnostics, pathDiags...)
	resolved.Diagnostics = append(resolved.Diagnostics, repoDiags...)
	return resolved, nil
}

// localLayerExcludedFieldNames returns the fields a project-local layer may
// not contribute to a session: the env that answers expansions and routes the
// global MCP layer, and the MCP sources a checkout would otherwise load as
// trusted files or inline specs. The settings probe excludes the whole layer
// on the same rule.
func localLayerExcludedFieldNames(l Layer) []string {
	var fields []string
	if len(l.Env) > 0 {
		fields = append(fields, EnvField)
	}
	if len(l.MCPConfigs) > 0 {
		fields = append(fields, MCPConfigsField)
	}
	if len(l.MCPs) > 0 {
		fields = append(fields, MCPsField)
	}
	return fields
}

// excludeLocalProjectFields drops the fields a project-local layer may not
// contribute to a session. The canonical file is checkout-controlled and the
// legacy file is user-private, but both are project-local settings: env and
// MCP sources belong in global, trusted repository, or per-launch settings.
func excludeLocalProjectFields(l Layer) (Layer, []Diagnostic) {
	fields := localLayerExcludedFieldNames(l)
	if len(fields) == 0 {
		return l, nil
	}
	// Env, MCPConfigs, and MCPs are the only fields named above, so clear them
	// together; nil and empty merge identically.
	l.Env, l.MCPConfigs, l.MCPs = nil, nil, nil
	diags := make([]Diagnostic, 0, len(fields))
	for _, field := range fields {
		diags = append(diags, Diagnostic{
			Layer:   LayerProject,
			Field:   field,
			Message: fmt.Sprintf("%s is not honored from the project-local launch layer; set it in global, trusted repository, or per-launch settings", field),
		})
	}
	return l, diags
}

// localLayerTouchesProbe reports whether the local project layer carries
// any field the settings probe consumes. Only such a layer can change what
// the probe reports, so only such a layer gets an exclusion note.
func localLayerTouchesProbe(l Layer) bool {
	return len(localLayerExcludedFieldNames(l)) > 0
}

// LoadProjectLayer reads the local project layer. The canonical path is
// <cwd>/.evener/launch.local.toml; the old hub-state path remains a read-only
// fallback so existing project defaults continue to apply until the layer is
// saved again.
func LoadProjectLayer(paths Paths) (Layer, []Diagnostic, error) {
	return loadProjectLayerFS(afero.NewOsFs(), paths)
}

func loadProjectLayerFS(fs afero.Fs, paths Paths) (Layer, []Diagnostic, error) {
	if _, err := fs.Stat(paths.ProjectFile); err == nil {
		layer, err := loadLayerFS(fs, paths.ProjectFile)
		return layer, nil, err
	} else if !errors.Is(err, os.ErrNotExist) {
		return Layer{}, nil, err
	}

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

func loadRepoLayer(cwd, stateRoot string) (*RepoStatus, Layer, []Diagnostic) {
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		return &RepoStatus{Path: filepath.Join(cwd, ".evener", "launch.toml"), Trust: TrustUntrusted}, Layer{}, []Diagnostic{{Layer: LayerRepo, Field: RepoLaunchConfigFile, Message: err.Error()}}
	}
	return loadRepoLayerFS(afero.NewOsFs(), cwd, stateRoot, project)
}

func loadRepoLayerFS(fs afero.Fs, cwd, stateRoot string, project identifier.Project) (*RepoStatus, Layer, []Diagnostic) {
	repoPath := filepath.Join(cwd, ".evener", "launch.toml")
	data, err := afero.ReadFile(fs, repoPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &RepoStatus{Path: repoPath, Trust: TrustAbsent}, Layer{}, nil
		}
		return &RepoStatus{Path: repoPath, Trust: TrustAbsent}, Layer{}, []Diagnostic{{
			Layer: LayerRepo, Field: RepoLaunchConfigFile,
			Message: fmt.Sprintf("read: %v", err),
		}}
	}
	hash, err := CanonicalHashTOML(data)
	if err != nil {
		return &RepoStatus{Path: repoPath, Trust: TrustUntrusted, Preview: string(data)}, Layer{}, []Diagnostic{{
			Layer: LayerRepo, Field: RepoLaunchConfigFile,
			Message: fmt.Sprintf("hash: %v", err),
		}}
	}
	var meta Meta
	if metaPath := userdirs.Subdir(stateRoot, filepath.Join("projects", project.ID, "meta.toml")); metaPath != "" {
		meta, _ = loadMetaFS(fs, metaPath)
	}
	state := ComputeTrustState(hash, meta)

	status := &RepoStatus{Path: repoPath, Hash: hash, Trust: state}
	if state != TrustTrusted {
		status.Preview = string(data)
	}

	var layer Layer
	var diags []Diagnostic
	if state == TrustTrusted {
		returnLayer, returnDiags := decodeTrustedRepoLayer(cwd, data, tomlDecode)
		layer, diags = returnLayer, returnDiags
	}
	return status, layer, diags
}

func decodeTrustedRepoLayer(repoRoot string, data []byte, decode func([]byte, any) (toml.MetaData, error)) (Layer, []Diagnostic) {
	var layer Layer
	metadata, err := decode(data, &layer)
	if err != nil {
		return Layer{}, []Diagnostic{{Layer: LayerRepo, Field: RepoLaunchConfigFile, Message: err.Error()}}
	}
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
