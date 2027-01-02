package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/fspaths"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/commitprovenance"
	"primeradiant.com/evener/internal/launchconfig"
)

// errNoLaunchConfigRoot is what a launch settings write answers when no user
// config root resolves. Saving the global or project layer under a relative or
// empty root would create the file in, or fail against, the process working
// directory, so the write refuses outright.
var errNoLaunchConfigRoot = errors.New("launch config is unavailable: no user config root could be resolved")

// errEnabledPluginsPerLaunch refuses persisting a plugin selection: it belongs
// to one launch, never to a saved layer.
var errEnabledPluginsPerLaunch = errors.New("enabledPlugins is per-launch only")

// errCommitProvenanceScope refuses persisting the field in a project layer: it
// is a global default and a per-launch override, never project-specific.
var errCommitProvenanceScope = errors.New(launchconfig.CommitProvenanceScopeMessage)

// errSessionSpawningScope refuses persisting the field in a project layer: it
// is a global default and a per-launch override, never project-specific.
var errSessionSpawningScope = errors.New(launchconfig.SessionSpawningScopeMessage)

// hubLaunchController owns the evener/launch/* RPC handlers.
type hubLaunchController struct {
	stateRoot string
	now       func() time.Time
	// getenv reads the fallback env (EVENER_MODEL etc.) for
	// ApplyRuntimeDefaults. A seam so tests inject a fixed environment
	// instead of reading the ambient one (deterministic default tests).
	getenv func(string) string
	// hubAPILogDefault is the hub.toml api_log floor: what a hub-spawned
	// session runs with when no launch layer set api_log. The preview paths
	// apply it so the resolved view matches what Spawn actually launches
	// (HubSpawner injects the same default into the daemon argv).
	hubAPILogDefault bool

	commitMu sync.Mutex
	hook     hubcore.CommitHook[launchCommitted]
}

// launchCommitted is one launch settings write that applied: cwd and layer are
// the values the handler used to broadcast, kept raw the way the caller sent
// them.
type launchCommitted struct {
	CWD   string
	Layer string
}

// OnCommitted registers the controller's one post-commit sink. It runs after a
// layer or trust write actually applied - including a write whose follow-up
// resolution failed (hubcore.WriteApplied) - so the RPC layer cannot pair a write with
// its own broadcast, and a new handler cannot forget to.
func (c *hubLaunchController) OnCommitted(fn func(launchCommitted)) {
	if c == nil {
		return
	}
	c.commitMu.Lock()
	defer c.commitMu.Unlock()
	c.hook.OnCommitted(fn)
}

func (c *hubLaunchController) committed(cwd, layer string) {
	c.commitMu.Lock()
	c.hook.FireOutside(true, c.commitMu.Unlock, launchCommitted{CWD: cwd, Layer: layer})
}

var (
	hubLaunchResolve    = launchconfig.Resolve
	hubLaunchUpdateMeta = launchconfig.UpdateMeta
)

func newHubLaunchController(stateRoot string, hubAPILogDefault bool) *hubLaunchController {
	return newHubLaunchControllerWithEnv(stateRoot, os.Getenv, hubAPILogDefault)
}

func newHubLaunchControllerWithEnv(stateRoot string, getenv func(string) string, hubAPILogDefault bool) *hubLaunchController {
	if getenv == nil {
		getenv = os.Getenv
	}
	return &hubLaunchController{stateRoot: stateRoot, now: time.Now, getenv: getenv, hubAPILogDefault: hubAPILogDefault}
}

// resolveWithHubDefaults resolves the launch layers and applies the hub's own
// api_log floor ahead of the runtime defaults, so the effective view reports
// what a hub-spawned session would actually run with: the hub floor beats the
// builtin default but never an explicit launch-layer value.
func (c *hubLaunchController) resolveWithHubDefaults(cwd string, overrides launchconfig.Layer) (launchconfig.Resolved, error) {
	resolved, err := hubLaunchResolve(c.stateRoot, cwd, overrides)
	if err != nil {
		return launchconfig.Resolved{}, err
	}
	applyHubAPILogDefault(&resolved, c.hubAPILogDefault)
	mcp, err := launchconfig.MCPStatus(c.stateRoot, cwd)
	if err != nil {
		resolved.Diagnostics = append(resolved.Diagnostics, launchconfig.Diagnostic{
			Layer: launchconfig.LayerProject, Field: ".evener/mcp.json", Message: err.Error(),
		})
	}
	resolved.MCP = mcp
	named, err := launchconfig.NamedMCPStatuses(c.stateRoot, cwd, resolved.ProjectMCPConfigs)
	if err != nil {
		resolved.Diagnostics = append(resolved.Diagnostics, launchconfig.Diagnostic{
			Layer: launchconfig.LayerProject, Field: launchconfig.MCPConfigsField, Message: err.Error(),
		})
	}
	resolved.NamedMCP = named
	return resolved, nil
}

func (c *hubLaunchController) Schema(ctx context.Context, params appwire.EmptyParams) (appwire.LaunchOptionSchemaResponse, error) {
	opts := launchconfig.LaunchOptionSchema()
	out := appwire.LaunchOptionSchemaResponse{
		Options:  make([]appwire.LaunchOption, 0, len(opts)),
		Excluded: launchconfig.LaunchOptionExclusions(),
	}
	for _, opt := range opts {
		wire := appwire.LaunchOption{
			Field:               opt.Field,
			WireField:           opt.WireField,
			Label:               opt.Label,
			Description:         opt.Description,
			Group:               string(opt.Group),
			Kind:                string(opt.Kind),
			PathKind:            string(opt.PathKind),
			Repeatable:          opt.Repeatable,
			PerLaunch:           opt.PerLaunch,
			DebugOnly:           opt.DebugOnly,
			DriverSupport:       cloneBoolMap(opt.DriverSupport),
			BuiltinDefault:      opt.BuiltinDefault,
			BuiltinDefaultInt:   opt.BuiltinDefaultInt,
			BuiltinDefaultBool:  opt.BuiltinDefaultBool,
			BuiltinDefaultLabel: opt.BuiltinDefaultLabel,
		}
		for _, layer := range opt.DefaultableLayers {
			wire.DefaultableLayers = append(wire.DefaultableLayers, string(layer))
		}
		// Copied whole, not field by field: both are the appwire types, and the
		// schema slice is shared and must not be mutated through the response.
		if opt.EnvFallback != nil {
			envFallback := *opt.EnvFallback
			wire.EnvFallback = &envFallback
		}
		wire.Choices = append(wire.Choices, opt.Choices...)
		out.Options = append(out.Options, wire)
	}
	return out, nil
}

func (c *hubLaunchController) Resolve(ctx context.Context, params appwire.LaunchConfigResolveParams) (appwire.LaunchConfigResolved, error) {
	cwd, err := fspaths.CanonicalizeDir(params.CWD)
	if err != nil {
		return appwire.LaunchConfigResolved{}, appwire.InvalidParams("cwd: " + err.Error())
	}
	var overrides launchconfig.Layer
	if params.LaunchOverrides != nil {
		overrides = launchconfig.FromWire(*params.LaunchOverrides)
	}
	resolved, err := c.resolveWithHubDefaults(cwd, overrides)
	if err != nil {
		return appwire.LaunchConfigResolved{}, err
	}
	// The resolve RPC answers "what would a session started now run with",
	// so the effective view carries the env and builtin floors, not just the
	// file layers. Layers still win; the floors only fill unset fields.
	return launchconfig.ResolvedToWire(launchconfig.ApplyRuntimeDefaults(resolved, c.getenv, launchconfig.LaunchOptionSchema())), nil
}

func cloneBoolMap(in map[string]bool) map[string]bool {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]bool, len(in))
	maps.Copy(out, in)
	return out
}

func (c *hubLaunchController) GetLayer(ctx context.Context, params appwire.LaunchConfigGetLayerParams) (appwire.LaunchConfigLayer, error) {
	cwd, err := fspaths.CanonicalizeDir(params.CWD)
	if err != nil {
		return appwire.LaunchConfigLayer{}, appwire.InvalidParams("cwd: " + err.Error())
	}
	paths, err := launchconfig.PathsFor(c.stateRoot, cwd)
	if err != nil {
		return appwire.LaunchConfigLayer{}, err
	}
	var path string
	switch params.Layer {
	case "global":
		path = paths.Global
	case "project":
		layer, err := launchconfig.LoadProjectLayer(paths)
		if err != nil {
			return appwire.LaunchConfigLayer{}, err
		}
		return launchconfig.ToWire(layer), nil
	default:
		return appwire.LaunchConfigLayer{}, appwire.InvalidParams(fmt.Sprintf("layer %q is not writable", params.Layer))
	}
	layer, err := launchconfig.LoadLayer(path)
	if err != nil {
		return appwire.LaunchConfigLayer{}, err
	}
	return launchconfig.ToWire(layer), nil
}

func (c *hubLaunchController) SetLayer(ctx context.Context, params appwire.LaunchConfigSetLayerParams) (resp appwire.LaunchConfigResolved, err error) {
	// Every nil return below is a layer that reached the file; every earlier
	// path returns a refusal that wrote nothing.
	defer func() {
		if hubcore.WriteDidApply(err) {
			c.committed(params.CWD, params.Layer)
		}
	}()
	cwd, err := fspaths.CanonicalizeDir(params.CWD)
	if err != nil {
		return appwire.LaunchConfigResolved{}, appwire.InvalidParams("cwd: " + err.Error())
	}
	paths, err := launchconfig.PathsFor(c.stateRoot, cwd)
	if err != nil {
		return appwire.LaunchConfigResolved{}, err
	}
	var path string
	switch params.Layer {
	case "global":
		path = paths.Global
	case "project":
		path = paths.ProjectFile
	default:
		return appwire.LaunchConfigResolved{}, appwire.InvalidParams(fmt.Sprintf("layer %q is not writable", params.Layer))
	}
	if path == "" {
		return appwire.LaunchConfigResolved{}, errNoLaunchConfigRoot
	}
	if params.Config.EnabledPlugins != nil {
		return appwire.LaunchConfigResolved{}, hubcore.InvalidParamsFor(errEnabledPluginsPerLaunch)
	}
	layer := launchconfig.FromWire(params.Config)
	if layer.CommitProvenance != "" && !launchconfig.AllowsLayer(launchconfig.CommitProvenanceField, launchconfig.LayerName(params.Layer)) {
		return appwire.LaunchConfigResolved{}, hubcore.InvalidParamsFor(errCommitProvenanceScope)
	}
	if layer.CommitProvenance != "" {
		mode, err := commitprovenance.Normalize(layer.CommitProvenance)
		if err != nil {
			return appwire.LaunchConfigResolved{}, appwire.InvalidParams(err.Error())
		}
		layer.CommitProvenance = mode
	}
	if layer.SessionSpawning != nil && !launchconfig.AllowsLayer(launchconfig.SessionSpawningField, launchconfig.LayerName(params.Layer)) {
		return appwire.LaunchConfigResolved{}, hubcore.InvalidParamsFor(errSessionSpawningScope)
	}
	// Refuse credential keys in env before persisting.
	for k := range layer.Env {
		if launchconfig.IsCredentialEnvKey(k) {
			return appwire.LaunchConfigResolved{}, appwire.InvalidParams(fmt.Sprintf("env key %q looks like a credential; route through evener/auth/apiKey/set", k))
		}
	}
	// The global layer may be a dotfiles-managed symlink. Saving through the
	// link replaces it with a plain file and leaves the dotfiles copy stale, so
	// the write follows the link to its target. A path with nothing at the end
	// of it stays put so a first save creates the file the config root names,
	// and a link that is present but unresolvable (a loop) is refused rather
	// than clobbered.
	savePath := path
	if params.Layer == "global" {
		resolved, resolveErr := filepath.EvalSymlinks(path)
		switch {
		case resolveErr == nil:
			savePath = resolved
		case !errors.Is(resolveErr, fs.ErrNotExist):
			return appwire.LaunchConfigResolved{}, hubcore.SavedWrite(fmt.Errorf("launchconfig: resolve %s: %w", path, resolveErr))
		}
	}
	if params.Layer == "project" {
		if paths.Meta == "" {
			return appwire.LaunchConfigResolved{}, errNoLaunchConfigRoot
		}
		err := launchconfig.SaveLocalLayer(paths, cwd, layer, c.now())
		if errors.Is(err, launchconfig.ErrUnreviewed) {
			return appwire.LaunchConfigResolved{}, hubcore.InvalidParamsFor(err)
		}
		if err != nil {
			return appwire.LaunchConfigResolved{}, hubcore.SavedWrite(err)
		}
	} else if err := launchconfig.SaveLayer(savePath, layer); err != nil {
		return appwire.LaunchConfigResolved{}, hubcore.SavedWrite(err)
	}
	// The layer is on disk from here on, so every later failure is an applied
	// write: the resolution only reads it back, and every other client's launch
	// config is stale whatever it answers.
	resolved, err := c.resolveWithHubDefaults(cwd, launchconfig.Layer{})
	if err != nil {
		return appwire.LaunchConfigResolved{}, hubcore.WriteApplied(err)
	}
	// Same effective-view contract as Resolve: the save returns what a
	// session started now would run with, runtime floors included.
	return launchconfig.ResolvedToWire(launchconfig.ApplyRuntimeDefaults(resolved, c.getenv, launchconfig.LaunchOptionSchema())), nil
}

func (c *hubLaunchController) TrustRepo(ctx context.Context, params appwire.LaunchConfigTrustRepoParams) (resp appwire.LaunchConfigResolved, err error) {
	// The trust decision reaches the meta file on every nil return; earlier
	// refusals wrote nothing.
	defer func() {
		if hubcore.WriteDidApply(err) {
			c.committed(params.CWD, "repo")
		}
	}()
	cwd, err := fspaths.CanonicalizeDir(params.CWD)
	if err != nil {
		return appwire.LaunchConfigResolved{}, appwire.InvalidParams("cwd: " + err.Error())
	}
	resolved, err := c.resolveWithHubDefaults(cwd, launchconfig.Layer{})
	if err != nil {
		return appwire.LaunchConfigResolved{}, err
	}
	paths, err := launchconfig.PathsFor(c.stateRoot, cwd)
	if err != nil {
		return appwire.LaunchConfigResolved{}, err
	}
	if paths.Meta == "" {
		return appwire.LaunchConfigResolved{}, errNoLaunchConfigRoot
	}
	file := cmp.Or(params.File, "launch.toml")
	now := c.now()
	approveIn := func(decision func(*launchconfig.Meta) *launchconfig.MetaTrust) error {
		return hubLaunchUpdateMeta(paths.Meta, cwd, now, func(m *launchconfig.Meta) {
			trust := decision(m)
			*trust = trust.Approve(params.Hash, now)
		})
	}
	var status *launchconfig.RepoStatus
	var approve func() error
	switch file {
	case "launch.toml":
		status = resolved.Repo
		approve = func() error {
			return approveIn(func(m *launchconfig.Meta) *launchconfig.MetaTrust { return &m.Trust })
		}
	case "launch.local.toml":
		status = resolved.Local
		approve = func() error {
			return approveIn(func(m *launchconfig.Meta) *launchconfig.MetaTrust { return &m.LocalTrust })
		}
	case "mcp.json":
		// The hash picks the file. Without a match, any file that exists stands in,
		// so the mismatch is reported as a change rather than a missing file.
		status = resolved.MCP
		for _, named := range resolved.NamedMCP {
			if status == nil || status.Trust == launchconfig.TrustAbsent || named.Hash == params.Hash {
				status = named
			}
		}
		approve = func() error { return launchconfig.ApproveMCP(c.stateRoot, cwd, params.Hash, now) }
	default:
		return appwire.LaunchConfigResolved{}, appwire.InvalidParams(fmt.Sprintf("file %q does not need approval", file))
	}
	if status == nil || status.Trust == launchconfig.TrustAbsent {
		return appwire.LaunchConfigResolved{}, appwire.InvalidParams(fmt.Sprintf("no .evener/%s in this project", file))
	}
	if status.Hash == "" {
		return appwire.LaunchConfigResolved{}, appwire.InvalidParams(fmt.Sprintf(".evener/%s can't be read as settings; fix or remove it", file))
	}
	changed := appwire.WireError{Code: -32009, Message: "file changed since review"}
	if status.Hash != params.Hash {
		return appwire.LaunchConfigResolved{}, changed
	}
	err = approve()
	if errors.Is(err, launchconfig.ErrChangedSinceReview) {
		return appwire.LaunchConfigResolved{}, changed
	}
	if err != nil {
		return appwire.LaunchConfigResolved{}, hubcore.SavedWrite(err)
	}
	// The trust decision is recorded from here on; see SetLayer.
	resolved, err = c.resolveWithHubDefaults(cwd, launchconfig.Layer{})
	if err != nil {
		return appwire.LaunchConfigResolved{}, hubcore.WriteApplied(err)
	}
	return launchconfig.ResolvedToWire(launchconfig.ApplyRuntimeDefaults(resolved, c.getenv, launchconfig.LaunchOptionSchema())), nil
}
