package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/orphanpipe"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
)

const evenerLaunchCheckTimeout = 30 * time.Second

// evenerLaunchCheckWaitDelay bounds how long a launch-check's output pipe may
// stay open after the check exits or its context ends. Killing the check does
// not close a pipe a grandchild inherited (a wrapper script around evener is
// enough), and without this the call would wait for that grandchild however
// long it lives, turning evenerLaunchCheckTimeout into no bound at all. A
// check with no stray children reaches EOF at exit and never waits on it.
const evenerLaunchCheckWaitDelay = time.Second

// daemonLaunchOutputLimit bounds how much of a failed launch's daemon log is
// quoted back to the operator as the reason it would not start.
const daemonLaunchOutputLimit = 64 * 1024

// preExecSpawnError marks a Spawn error that happened before cmd.Start()
// succeeded, proving no child process was started.
type preExecSpawnError struct{ err error }

func (e preExecSpawnError) Error() string { return e.err.Error() }
func (e preExecSpawnError) Unwrap() error { return e.err }

func wrapPreExecSpawnError(err error) error {
	if _, already := errors.AsType[preExecSpawnError](err); already {
		return err
	}
	return preExecSpawnError{err: err}
}

func spawnRefusedBeforeCreation(err error, acpHarness string) bool {
	if _, pre := errors.AsType[preExecSpawnError](err); pre {
		return true
	}
	if acpHarness == "" {
		return false
	}
	// The worker's own exit code is the authority, whether it exited by itself
	// or answered the stop sent when its rendezvous deadline passed. A worker
	// that never exited by itself carries no exit error, so it stays uncertain.
	exit, ok := errors.AsType[*exec.ExitError](err)
	return ok && acpStartRefusalExitCode(exit.ExitCode())
}

// The worker reserves these exit codes for fresh starts that provably created
// no session: the binding was refused for sign-in, or the start failed with its
// harness confirmed exited. Either way the launch is refused rather than
// uncertain, so the person's draft stays retryable after repair.
func acpStartRefusalExitCode(code int) bool {
	return code == cmdutil.ExitACPStartAuthRequired || code == cmdutil.ExitACPStartRefused
}

var (
	spawnMkdirAll                   = os.MkdirAll
	spawnMkdirTemp                  = os.MkdirTemp
	spawnWriteFile                  = os.WriteFile
	spawnRemoveAll                  = os.RemoveAll
	listEvenerLaunchModelContractFn = listEvenerLaunchModelContract
	listRendezvousForWait           = rendezvous.List
	startResumeChild                = startResumeCommand
)

// daemonProcessCommand builds the subprocess that runs an `evener serve`
// daemon from its already-resolved binary, argv and environment. It is the
// external process-launch seam: production builds a plain exec.Cmd, and the
// rendezvous wait, listeners, serve admission/release and every hub-side
// algorithm stay real on both paths. A test replaces it to run the real serve
// lifecycle from a cmd/evener test-binary entry while the resolved argv and
// env are passed through unchanged.
//
// The env belongs to the command because the two daemon launch sites assign it
// exactly once, here; a caller-side assignment after this returns would
// silently drop anything the seam added.
var daemonProcessCommand = func(binary string, args, env []string) *exec.Cmd {
	cmd := exec.Command(binary, args...) //nolint:noctx // detached daemon must outlive ctx (see spawnDaemon)
	cmd.Env = env
	return cmd
}

// HubSpawner fulfills the hubcore.Spawner interface using spawnDaemonWithProviderConfig.
type HubSpawner struct {
	Cfg                 Config
	EvenerBinary        string // path to the evener binary; "" → "evener" on PATH
	RunDir              string
	HubToken            string
	Registry            *hubcore.ProviderRegistry // live registry the credential gate reads
	ProvidersConfigPath string                    // providers.toml the child reads as its user layer
	CredentialsPath     string                    // credentials.toml the child resolves keys from
	NoUserLayer         bool                      // the tri-state from EVENER_PROVIDERS_CONFIG: present and empty means no user layer (spec §10)
	// LaunchConfigRoot and NoLaunchConfigUserLayer are the normalized paired
	// tri-state forwarded to every child as EVENER_LAUNCH_CONFIG_ROOT.
	LaunchConfigRoot        string
	NoLaunchConfigUserLayer bool
	// MCPOAuthStoreRoot is the hub's resolved host-local MCP OAuth credential
	// store root, pinned into every spawned child as
	// EVENER_MCP_OAUTH_STORE_ROOT.
	MCPOAuthStoreRoot string
}

// ProviderAvailabilitySupported reads the selected runtime's capability without
// loading providers.toml, enumerating models, or contacting a provider.
func (h *HubSpawner) ProviderAvailabilitySupported(ctx context.Context) (bool, error) {
	stdout, err := runEvenerLaunchCheck(ctx, h.EvenerBinary, os.Environ())
	if err != nil {
		return false, fmt.Errorf("selected runtime launch-check: %w", err)
	}
	var response struct {
		LaunchFlags []string `json:"launch_flags"`
	}
	if err := json.Unmarshal(stdout, &response); err != nil {
		return false, fmt.Errorf("selected runtime launch-check response: %w", err)
	}
	return slices.Contains(response.LaunchFlags, appwire.ProviderAvailabilityLaunchFlag), nil
}

type EvenerLaunchModelLister interface {
	ListLaunchModels(context.Context) ([]appwire.ModelDescriptor, error)
}

type EvenerLaunchModelContractLister interface {
	ListLaunchModelContract(context.Context) (appwire.ModelListResponse, error)
}

type EvenerLaunchModelContractWorkingDirLister interface {
	ListLaunchModelContractForWorkingDir(context.Context, string) (appwire.ModelListResponse, error)
}

func (h *HubSpawner) ListLaunchModels(ctx context.Context) ([]appwire.ModelDescriptor, error) {
	resp, err := h.ListLaunchModelContract(ctx)
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

func (h *HubSpawner) ListLaunchModelContract(ctx context.Context) (appwire.ModelListResponse, error) {
	stateDir, err := resolveEvenerLaunchStateDir("", nil)
	if err != nil {
		return appwire.ModelListResponse{}, err
	}
	childConfig, err := prepareChildProviderConfig(h.ProvidersConfigPath, h.NoUserLayer, h.Registry, nil)
	if err != nil {
		return appwire.ModelListResponse{}, err
	}
	defer childConfig.cleanup()
	parentEnv := os.Environ()
	env := childConfig.environment(launchconfig.EnvInputs{
		Resolved:                launchconfig.Resolved{},
		RunDir:                  h.RunDir,
		StateDir:                stateDir,
		HubStateRoot:            h.Cfg.HubStateRoot,
		MCPOAuthStoreRoot:       h.MCPOAuthStoreRoot,
		HubToken:                h.HubToken,
		ParentEnv:               parentEnv,
		ProvidersConfigPath:     childConfig.path,
		NoUserLayer:             childConfig.noUserLayer,
		CredentialsPath:         h.CredentialsPath,
		LaunchConfigRoot:        h.LaunchConfigRoot,
		NoLaunchConfigUserLayer: h.NoLaunchConfigUserLayer,
	})
	return listEvenerLaunchModelContractFn(ctx, h.EvenerBinary, env)
}

func (h *HubSpawner) ListLaunchModelContractForWorkingDir(ctx context.Context, workingDir string) (appwire.ModelListResponse, error) {
	stateDir, err := resolveEvenerLaunchStateDir(workingDir, nil)
	if err != nil {
		// The spawn form lets a user type a working directory that does not
		// exist yet (preflight offers to create it on submit), and the model
		// picker loads its launchable set scoped by that cwd. A not-yet-created
		// directory fails project resolution at EvalSymlinks with fs.ErrNotExist;
		// failing the whole model list here empties the picker before the
		// directory is ever created. Fall back to the unscoped state dir — the
		// same resolveEvenerLaunchStateDir("", nil) ListLaunchModelContract
		// uses — so the launchable set loads against the default project
		// identity. A non-NotExist error (permissions, etc.) still propagates.
		if !errors.Is(err, fs.ErrNotExist) {
			return appwire.ModelListResponse{}, err
		}
		stateDir, err = resolveEvenerLaunchStateDir("", nil)
		if err != nil {
			return appwire.ModelListResponse{}, err
		}
	}
	childConfig, err := prepareChildProviderConfig(h.ProvidersConfigPath, h.NoUserLayer, h.Registry, nil)
	if err != nil {
		return appwire.ModelListResponse{}, err
	}
	defer childConfig.cleanup()
	parentEnv := os.Environ()
	env := childConfig.environment(launchconfig.EnvInputs{
		Resolved:                launchconfig.Resolved{},
		RunDir:                  h.RunDir,
		StateDir:                stateDir,
		HubStateRoot:            h.Cfg.HubStateRoot,
		MCPOAuthStoreRoot:       h.MCPOAuthStoreRoot,
		HubToken:                h.HubToken,
		ParentEnv:               parentEnv,
		ProvidersConfigPath:     childConfig.path,
		NoUserLayer:             childConfig.noUserLayer,
		CredentialsPath:         h.CredentialsPath,
		LaunchConfigRoot:        h.LaunchConfigRoot,
		NoLaunchConfigUserLayer: h.NoLaunchConfigUserLayer,
	})
	return listEvenerLaunchModelContractFn(ctx, h.EvenerBinary, env)
}

// projectEndpointEnvExclusions names the environment inputs that resolve a
// configured provider's endpoint, so the checkout-controlled project layer
// cannot redirect a launch. When the project layer sets no env vars, nothing
// can be stripped and the scan is skipped. Otherwise the names come from the
// configuration the child actually reads — using the runtime catalog cache so
// cache-only bases resolve the same way the hub and child do — without letting
// the project layer redirect XDG_STATE_HOME or HOME. A syntactically unreadable
// file fails the launch rather than falling back to the hub's registry.
func (h *HubSpawner) projectEndpointEnvExclusions(providersConfigPath string, noUserLayer bool, resolved launchconfig.Resolved) ([]string, error) {
	if len(resolved.Layers[launchconfig.LayerProject].Env) == 0 {
		return nil, nil
	}
	if value, ok := resolved.Effective.Env[envvars.EVENERProvidersConfig.Name]; ok {
		providersConfigPath = value
		noUserLayer = value == ""
	}
	trustedEnv := trustedLaunchEnvLookup(resolved)
	if noUserLayer {
		reg, err := registry.Load(registry.WithNoUserLayer(), registry.WithOffline(true), registry.WithEnv(trustedEnv))
		if err != nil {
			return nil, fmt.Errorf("load built-in provider endpoints: %w", err)
		}
		return reg.EndpointEnvNames(), nil
	}
	if providersConfigPath != "" {
		reg, err := registry.Load(registry.WithConfigPath(providersConfigPath), registry.WithOffline(true), registry.WithEnv(trustedEnv))
		if err != nil {
			return nil, fmt.Errorf("load child provider configuration: %w", err)
		}
		return reg.EndpointEnvNames(), nil
	}
	if h.Registry == nil {
		return nil, nil
	}
	reg := h.Registry.Get()
	if reg == nil {
		return nil, nil
	}
	return reg.EndpointEnvNames(), nil
}

// trustedLaunchEnvLookup resolves environment variables from trusted launch
// layers (per-launch, trusted repo, global) and the hub process environment,
// excluding the checkout-controlled project layer.
func trustedLaunchEnvLookup(resolved launchconfig.Resolved) func(string) (string, bool) {
	return func(key string) (string, bool) {
		for _, layer := range []launchconfig.LayerName{launchconfig.LayerLaunch, launchconfig.LayerRepo, launchconfig.LayerGlobal} {
			if v, ok := resolved.Layers[layer].Env[key]; ok {
				return v, true
			}
		}
		return os.LookupEnv(key)
	}
}

func (h *HubSpawner) Spawn(ctx context.Context, req hubcore.SpawnRequest) (_ rendezvous.Entry, spawnErr error) {
	preExec := true
	defer func() {
		if preExec && spawnErr != nil {
			spawnErr = wrapPreExecSpawnError(spawnErr)
		}
	}()
	timeout := h.Cfg.SpawnTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	if req.StateDir == "" {
		var err error
		if req.Project.ID != "" {
			req.StateDir, err = resolveStateDirForProject(req.Project, req.WorkingDir, req.Resolved.Effective.Env)
		} else {
			req.Project, req.StateDir, err = resolveEvenerLaunchProjectStateDir(req.WorkingDir, req.Resolved.Effective.Env)
		}
		if err != nil {
			return rendezvous.Entry{}, err
		}
	}
	if req.ACPHarness != "" {
		profile, err := lookupACPProfile(req.ACPHarness)
		if err != nil {
			d, ok := hubRefusalDiagnostic(ctx, req.ACPHarness, acpdiag.LauncherSession, req.WorkingDir, err, false)
			return rendezvous.Entry{}, acplaunch.WithDiagnostic(err, d, ok)
		}
		children, err := h.acpChildProfiles(profile, profile.MCPChildren())
		if err != nil {
			d, ok := hubRefusalDiagnostic(ctx, req.ACPHarness, acpdiag.LauncherSession, req.WorkingDir, err, false)
			return rendezvous.Entry{}, acplaunch.WithDiagnostic(err, d, ok)
		}
		req.RunDir = h.RunDir
		req.Env = h.acpOwnerEnvironment(profile, children, req.StateDir)
		preExec = false
		return spawnDaemonWithProviderConfig(ctx, h.EvenerBinary, h.RunDir, req, timeout, os.Stderr, nil)
	}
	resolved, cleanup, err := prepareResolvedForSpawn(req.StateDir, req.Resolved)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	defer cleanup()
	req.Resolved = resolved
	// The idle-retirement deadline is a runtime launch parameter owned by the
	// Hub's config, assigned AFTER layer resolution/materialization on both
	// launch paths (resume's resolved is a historical reconstruction — the
	// timeout must reflect the Hub's CURRENT config, not the past launch's).
	req.Resolved.DaemonIdleTimeout = h.Cfg.DaemonIdleTimeout
	req.Resolved.DaemonNice = h.Cfg.DaemonNice
	// A start-time property, assigned here rather than read from launch config:
	// only a start request can grant it, and the daemon persists it itself.
	req.Resolved.Manager = req.Manager
	applyHubAPILogDefault(&req.Resolved, h.Cfg.APILog)
	req.RunDir = h.RunDir
	if req.Resolved.Effective.AppReplaySize != nil {
		req.AppReplaySize = *req.Resolved.Effective.AppReplaySize
	}
	childConfig, err := prepareChildProviderConfig(h.ProvidersConfigPath, h.NoUserLayer, h.Registry, req.Resolved.Effective.Env)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	defer childConfig.cleanupUnowned()
	projectEnvExclusions, err := h.projectEndpointEnvExclusions(childConfig.path, childConfig.noUserLayer, req.Resolved)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	parentEnv := os.Environ()
	req.Env = childConfig.environment(launchconfig.EnvInputs{
		Resolved:                req.Resolved,
		ParentEnv:               parentEnv,
		RunDir:                  h.RunDir,
		StateDir:                req.StateDir,
		HubStateRoot:            h.Cfg.HubStateRoot,
		MCPOAuthStoreRoot:       h.MCPOAuthStoreRoot,
		HubToken:                h.HubToken,
		ProvidersConfigPath:     childConfig.path,
		NoUserLayer:             childConfig.noUserLayer,
		CredentialsPath:         h.CredentialsPath,
		ProjectEnvExclusions:    projectEnvExclusions,
		LaunchConfigRoot:        h.LaunchConfigRoot,
		NoLaunchConfigUserLayer: h.NoLaunchConfigUserLayer,
	})
	if err := validateProviderCredentials(req.Provider, req.Resolved.Effective.Model, h.Registry); err != nil {
		return rendezvous.Entry{}, err
	}
	if cheapProvider, cheapModel, ok := cmdutil.CrossProviderFastCheapRef(req.Resolved.Effective.FastCheapModel, req.Provider); ok {
		if err := validateProviderCredentials(cheapProvider, cheapModel, h.Registry); err != nil {
			return rendezvous.Entry{}, err
		}
	}
	if err := validateEvenerLaunchContract(ctx, h.EvenerBinary, req.Resolved.Effective.Model, req.Env); err != nil {
		return rendezvous.Entry{}, err
	}
	preExec = false
	return spawnDaemonWithProviderConfig(ctx, h.EvenerBinary, h.RunDir, req, timeout, os.Stderr, childConfig)
}

// acpOwnerEnvironment is the environment of the evener serve owner of an ACP
// session. Only that owner receives the hub token; the vendor process receives
// the profile's filtered environment plus the declared env of the allowlisted
// child harnesses from it.
func (h *HubSpawner) acpOwnerEnvironment(profile acpprofile.Profile, children []acpprofile.Profile, stateDir string) []string {
	return launchconfig.ToEnv(launchconfig.EnvInputs{
		ParentEnv:               acpprofile.OwnerEnvironment(os.Environ(), profile, children),
		RunDir:                  h.RunDir,
		StateDir:                stateDir,
		HubStateRoot:            h.Cfg.HubStateRoot,
		MCPOAuthStoreRoot:       h.MCPOAuthStoreRoot,
		HubToken:                h.HubToken,
		LaunchConfigRoot:        h.LaunchConfigRoot,
		NoLaunchConfigUserLayer: h.NoLaunchConfigUserLayer,
	})
}

// acpChildProfiles resolves the parent profile's allowlisted child harnesses.
// An uninstalled or launch-blocked child contributes nothing and never fails
// the parent's launch. Pi suppresses parent child binding on this pin.
func (h *HubSpawner) acpChildProfiles(parent acpprofile.Profile, allowlist []string) ([]acpprofile.Profile, error) {
	if parent.ID == "pi" || len(allowlist) == 0 {
		return nil, nil
	}
	out := make([]acpprofile.Profile, 0, len(allowlist))
	for _, id := range allowlist {
		child, err := lookupACPProfile(id)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		out = append(out, child)
	}
	return out, nil
}

// acpResumeChildren intersects the allowlist the session recorded as enabled
// with the current profile's allowlist: a narrowed session meta and a profile
// that has since revoked a child both drop it. A missing meta contributes no
// enabled children rather than failing the resume of an already-started ACP
// session.
func (h *HubSpawner) acpResumeChildren(profile acpprofile.Profile, req hubcore.ResumeRequest) ([]acpprofile.Profile, error) {
	if profile.ID == "pi" {
		return nil, nil
	}
	var enabled []string
	if req.StateDir != "" && req.SessionID != "" {
		if meta, err := schema.LoadSessionMeta(req.StateDir, req.SessionID); err == nil {
			enabled = meta.MCPChildrenEnabled
		}
	}
	allow := profile.MCPChildren()
	var ids []string
	for _, id := range enabled {
		if slices.Contains(allow, id) {
			ids = append(ids, id)
		}
	}
	return h.acpChildProfiles(profile, ids)
}

func (h *HubSpawner) Resume(ctx context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
	// The rendezvous wait must cover the daemon's whole state restore, not
	// just process startup; resumeRendezvousTimeout carries the rationale.
	timeout := resumeRendezvousTimeout
	if req.ACPHarness != "" {
		profile, err := lookupACPProfile(req.ACPHarness)
		if err != nil {
			d, ok := hubRefusalDiagnostic(ctx, req.ACPHarness, acpdiag.LauncherResume, req.WorkingDir, err, false)
			return rendezvous.Entry{}, acplaunch.WithDiagnostic(err, d, ok)
		}
		children, err := h.acpResumeChildren(profile, req)
		if err != nil {
			d, ok := hubRefusalDiagnostic(ctx, req.ACPHarness, acpdiag.LauncherResume, req.WorkingDir, err, false)
			return rendezvous.Entry{}, acplaunch.WithDiagnostic(err, d, ok)
		}
		req.RunDir = h.RunDir
		req.Env = h.acpOwnerEnvironment(profile, children, req.StateDir)
		return resumeDaemonWithProviderConfig(ctx, h.EvenerBinary, h.RunDir, req, timeout, os.Stderr, nil)
	}
	if req.StateDir == "" {
		var err error
		if req.Project.ID != "" {
			req.StateDir, err = resolveStateDirForProject(req.Project, req.WorkingDir, req.Resolved.Effective.Env)
		} else {
			req.Project, req.StateDir, err = resolveEvenerLaunchProjectStateDir(req.WorkingDir, req.Resolved.Effective.Env)
		}
		if err != nil {
			return rendezvous.Entry{}, err
		}
	}
	resolved, cleanup, err := prepareResolvedForSpawn(req.StateDir, req.Resolved)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	defer cleanup()
	req.Resolved = resolved
	// The idle-retirement deadline is a runtime launch parameter owned by the
	// Hub's config, assigned AFTER layer resolution/materialization on both
	// launch paths (resume's resolved is a historical reconstruction — the
	// timeout must reflect the Hub's CURRENT config, not the past launch's).
	req.Resolved.DaemonIdleTimeout = h.Cfg.DaemonIdleTimeout
	req.Resolved.DaemonNice = h.Cfg.DaemonNice
	applyHubAPILogDefault(&req.Resolved, h.Cfg.APILog)
	req.RunDir = h.RunDir
	if req.Resolved.Effective.AppReplaySize != nil {
		req.AppReplaySize = *req.Resolved.Effective.AppReplaySize
	}
	childConfig, err := prepareChildProviderConfig(h.ProvidersConfigPath, h.NoUserLayer, h.Registry, req.Resolved.Effective.Env)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	defer childConfig.cleanupUnowned()
	projectEnvExclusions, err := h.projectEndpointEnvExclusions(childConfig.path, childConfig.noUserLayer, req.Resolved)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	parentEnv := os.Environ()
	req.Env = childConfig.environment(launchconfig.EnvInputs{
		Resolved:                req.Resolved,
		ParentEnv:               parentEnv,
		RunDir:                  h.RunDir,
		StateDir:                req.StateDir,
		HubStateRoot:            h.Cfg.HubStateRoot,
		MCPOAuthStoreRoot:       h.MCPOAuthStoreRoot,
		HubToken:                h.HubToken,
		ProvidersConfigPath:     childConfig.path,
		NoUserLayer:             childConfig.noUserLayer,
		CredentialsPath:         h.CredentialsPath,
		ProjectEnvExclusions:    projectEnvExclusions,
		LaunchConfigRoot:        h.LaunchConfigRoot,
		NoLaunchConfigUserLayer: h.NoLaunchConfigUserLayer,
	})
	if req.Provider != "" {
		// The resume request carries the model the session persisted
		// (resumeRequestForConfig builds it from the session meta), so the
		// gate judges the very model the resumed session runs — a row may
		// override the auth scheme, and the instance view can vouch for a
		// launch that model cannot authenticate. The child's arguments stay
		// model-stripped (buildResumeArgs) and the launch-contract check
		// below stays model-blind; only the credential gate is model-aware.
		if err := validateProviderCredentials(req.Provider, req.Resolved.Effective.Model, h.Registry); err != nil {
			return rendezvous.Entry{}, err
		}
	}
	// Resume must validate only the daemon/app-wire contract. The resumed
	// session's persisted metadata, not ambient launch config, selects the model;
	// passing req.Resolved.Effective.Model here can reject an otherwise-valid
	// resume because of a stale launch-config model. An explicit pick re-decides
	// the model the resume starts on, so it earns the same live-listing judgment
	// a fresh launch's model gets: launch-check refuses an unlisted or disabled
	// pick before any child starts, which refuses the whole resume.
	launchCheckModel := ""
	if req.ModelOverride != "" {
		launchCheckModel = req.ModelOverride
	}
	if err := validateEvenerLaunchContract(ctx, h.EvenerBinary, launchCheckModel, req.Env); err != nil {
		return rendezvous.Entry{}, err
	}
	return resumeDaemonWithProviderConfig(ctx, h.EvenerBinary, h.RunDir, req, timeout, os.Stderr, childConfig)
}

func prepareResolvedForSpawn(stateDir string, resolved launchconfig.Resolved) (launchconfig.Resolved, func(), error) {
	effective := &resolved.Effective
	if effective.SystemPromptMode != "inline" && effective.SystemPromptAppendMode != "inline" {
		return resolved, func() {}, nil
	}
	if stateDir == "" {
		return launchconfig.Resolved{}, nil, errors.New("state dir is required for inline system prompts")
	}
	if err := spawnMkdirAll(stateDir, 0o700); err != nil {
		return launchconfig.Resolved{}, nil, fmt.Errorf("create state dir for inline prompts: %w", err)
	}
	tempDir, err := spawnMkdirTemp(stateDir, "inline-prompts-")
	if err != nil {
		return launchconfig.Resolved{}, nil, fmt.Errorf("create inline prompt dir: %w", err)
	}
	cleanupPartial := func() { _ = spawnRemoveAll(tempDir) }
	writePrompt := func(name, text string) (string, error) {
		path := filepath.Join(tempDir, name)
		if err := spawnWriteFile(path, []byte(text), 0o600); err != nil {
			return "", err
		}
		return path, nil
	}

	if effective.SystemPromptMode == "inline" {
		path, err := writePrompt("system-prompt.md", effective.SystemPromptText)
		if err != nil {
			cleanupPartial()
			return launchconfig.Resolved{}, nil, fmt.Errorf("write inline system prompt: %w", err)
		}
		effective.SystemPromptMode = "file"
		effective.SystemPromptFile = path
		effective.SystemPromptText = ""
	}
	if effective.SystemPromptAppendMode == "inline" {
		path, err := writePrompt("system-prompt-append.md", effective.SystemPromptAppendText)
		if err != nil {
			cleanupPartial()
			return launchconfig.Resolved{}, nil, fmt.Errorf("write inline system prompt append: %w", err)
		}
		effective.SystemPromptAppendMode = "file"
		effective.SystemPromptAppendFile = path
		effective.SystemPromptAppendText = ""
	}
	// Once preparation succeeds, the daemon/session state directory owns these
	// files. They must remain available after the hub RPC returns because the
	// daemon can reuse the resolved session config later.
	return resolved, func() {}, nil
}

// applyHubAPILogDefault fills the hub.toml api_log setting into a resolved
// launch config as the floor default: it applies only when every launch layer
// left api_log unset, so an explicit per-session choice (either direction)
// always wins over the hub-wide default. The floor pins BOTH directions into
// the child argv rather than deferring to the child binary's own default:
// an evener predating the api_log flag still records by default, which would
// silently defeat the hub's opt-out, so the hub-wide policy must be explicit
// even when it matches what a current binary would do anyway. Mutating the
// copy in req.Resolved is safe because Resolved was copied by value out of
// the resolver.
func applyHubAPILogDefault(resolved *launchconfig.Resolved, apiLog bool) {
	if resolved == nil || resolved.Effective.APILog != nil {
		return
	}
	value := apiLog
	resolved.Effective.APILog = &value
	if resolved.Provenance == nil {
		resolved.Provenance = map[string]launchconfig.LayerName{}
	}
	resolved.Provenance["api_log"] = launchconfig.LayerHub
}

// buildSpawnArgs assembles the arg slice for `evener serve` from a hubcore.SpawnRequest.
//
// Always passes --addr 127.0.0.1:0 so the daemon binds an ephemeral port,
// which it reports via its rendezvous file.
func buildSpawnArgs(req hubcore.SpawnRequest) []string {
	args := []string{"--addr", "127.0.0.1:0"}
	if req.WorkingDir != "" {
		args = append(args, "--dir", req.WorkingDir)
	}
	if req.StateDir != "" {
		args = append(args, "--state-dir", req.StateDir)
	}
	if req.RunDir != "" {
		args = append(args, "--run-dir", req.RunDir)
	}
	if req.ACPHarness != "" {
		args = append(args, "--acp-harness", req.ACPHarness)
		for _, choice := range req.ConfigOptions {
			args = append(args, "--acp-config-option", choice.ConfigID+"="+choice.Value)
		}
		return args
	}
	if req.PluginRoot != "" {
		args = append(args, "--plugin-root", req.PluginRoot)
	}
	if req.AgentsDocPath != "" {
		args = append(args, "--agents-doc", req.AgentsDocPath)
	}
	if req.AppReplaySize > 0 {
		args = append(args, "--app-replay-size", strconv.Itoa(req.AppReplaySize))
	}
	args = append(args, launchconfig.ToArgs(req.Resolved)...)
	return args
}

func buildResumeArgs(req hubcore.ResumeRequest) []string {
	args := []string{"serve", "--addr", "127.0.0.1:0", "--resume", req.SessionID}
	if req.WorkingDir != "" {
		args = append(args, "--dir", req.WorkingDir)
	}
	if req.StateDir != "" {
		args = append(args, "--state-dir", req.StateDir)
	}
	if req.RunDir != "" {
		args = append(args, "--run-dir", req.RunDir)
	}
	if req.ACPHarness != "" {
		return append(args, "--acp-harness", req.ACPHarness)
	}
	if req.AgentsDocPath != "" {
		args = append(args, "--agents-doc", req.AgentsDocPath)
	}
	if req.AppReplaySize > 0 {
		args = append(args, "--app-replay-size", strconv.Itoa(req.AppReplaySize))
	}
	resumeResolved := req.Resolved
	resumeResolved.Effective.Model = ""
	resumeResolved.Effective.FastCheapModel = ""
	resumeResolved.Effective.ModelFallbacks = nil
	// Manager must never be passed on resume. The resumed daemon restores it from
	// the session's own persisted meta, which is the authority for a session that
	// already exists; rendering it here would let a resume re-decide a start-time
	// property the session already owns.
	resumeResolved.Manager = false
	if resumeResolved.Provenance[launchconfig.CommitProvenanceField] != launchconfig.LayerLaunch {
		// A resume keeps the mode saved with the session. Only an explicit
		// launch-layer override replaces it.
		resumeResolved.Effective.CommitProvenance = ""
	}
	if resumeResolved.Provenance["compact_at_percent"] != launchconfig.LayerLaunch {
		// A resume keeps the trigger saved with the session; the builtin
		// default must not overwrite it. Only an explicit launch-layer
		// override replaces it.
		resumeResolved.Effective.CompactAtPercent = nil
	}
	if req.ModelOverride != "" {
		// An explicit pick is the one model a resume launches with: the strip
		// above keeps the meta-reconstructed model out of the child's
		// arguments, and the override is the model the resumed daemon starts
		// on.
		args = append(args, "--model", req.ModelOverride)
	}
	args = append(args, launchconfig.ToArgs(resumeResolved)...)
	return args
}

// spawnDaemonWithProviderConfig launches a `evener serve` subprocess from the
// given hubcore.SpawnRequest, then waits up to timeout for its rendezvous file
// to appear. hubLog is the hub's own stderr in production.
//
// Returns the rendezvous Entry on success, or error on timeout / spawn failure.
// Caller does NOT manage the subprocess lifecycle: the spawned daemon
// runs independently and lives until killed or sent /shutdown.
func spawnDaemonWithProviderConfig(ctx context.Context, evenerBinary string, runDir string, req hubcore.SpawnRequest, timeout time.Duration, hubLog io.Writer, providerConfig *childProviderConfig) (entry rendezvous.Entry, launchErr error) {
	preExec := true
	defer func() {
		if preExec && launchErr != nil {
			launchErr = wrapPreExecSpawnError(launchErr)
		}
	}()
	if evenerBinary == "" {
		evenerBinary = "evener"
	}
	// A fresh spawn cannot name the log after its session yet: the daemon mints
	// the id and reports it through rendezvous, so the file is adopted below.
	dlog, err := openDaemonLog(runDir, "")
	if err != nil {
		return rendezvous.Entry{}, err
	}
	args := append([]string{"serve"}, buildSpawnArgs(req)...)
	// A fresh ACP worker saves its failure diagnostic to a file beside the
	// daemon log, named before the log is adopted under its session id so every
	// failure path before rendezvous reads the same file. The path travels in
	// the environment, which a worker from an earlier release ignores; a flag
	// it does not know would stop it before it starts. This function removes
	// the file on every path and is its only remover.
	env := req.Env
	diagnosticFile := ""
	if req.ACPHarness != "" {
		diagnosticFile = dlog.path + ".diagnostic.json"
		defer func() { _ = os.Remove(diagnosticFile) }()
		if env == nil {
			env = os.Environ()
		}
		env = append(slices.Clone(env), envvars.EVENERACPDiagnosticFile.Assignment(diagnosticFile))
	}

	// NOT CommandContext: the spawned daemon must outlive this call's ctx (it
	// runs independently until killed or sent /shutdown). ctx scopes only the
	// rendezvous wait below; on timeout we kill the process explicitly.
	cmd := daemonProcessCommand(evenerBinary, args, env)
	cmd.SysProcAttr = daemonSysProcAttr()
	dlog.attach(cmd)

	startedAt := time.Now()
	_, err = startDaemonWithNice(req.Resolved.DaemonNice, hubLog, func() (struct{}, int, error) {
		if err := cmd.Start(); err != nil {
			return struct{}{}, 0, err
		}
		return struct{}{}, cmd.Process.Pid, nil
	})
	if err != nil {
		dlog.close()
		// Nothing was ever written to it and no session will ever claim it.
		dlog.removeIfPending()
		return rendezvous.Entry{}, fmt.Errorf("start daemon: %w", err)
	}
	preExec = false
	_, _ = io.WriteString(hubLog, daemonLaunchBanner(cmd.Process.Pid))
	cleanupProvider := providerConfig.transferToChild()
	// The child holds its own descriptor from here on.
	dlog.close()
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		cleanupProvider()
		exited <- err
	}()

	waitCtx, cancel := withRendezvousTimeout(ctx, timeout)
	defer cancel()
	entry, err = waitForRendezvousOrExit(waitCtx, runDir, cmd.Process.Pid, exited, WithStartedAfter(startedAt))
	if err != nil {
		if errors.Is(err, errExitedBeforeRendezvous) {
			// The worker already exited and the wait goroutine reaped it: there
			// is nothing to signal and nothing left to grant grace to, so the
			// failure must not sit through the teardown wait.
			tail := dlog.tail(daemonLaunchOutputLimit)
			failure := launchFailureError(launchFailurePrefix("daemon spawn", err), err, tail)
			d, ok := recordLaunchDiagnostic(hubLog, diagnosticFile, acpdiag.RecordLaunchFile)
			dlog.removeIfPending()
			return rendezvous.Entry{}, acplaunch.WithDiagnostic(failure, d, ok)
		}
		// Cancel the worker instead of killing it outright: its own teardown
		// ends the harness process group and retires the vendor claim, which a
		// forced kill skips — and an ACP worker still negotiating has not
		// written that claim yet. A worker that does not answer cancellation
		// gets the forced kill after the bounded grace.
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case exitErr := <-exited:
			// The worker's own exit cause is the one account of how it answered
			// the signal, so it joins the rendezvous failure the caller reads.
			if exitErr != nil {
				err = errors.Join(err, exitErr)
			}
		case <-time.After(spawnStopGrace):
			_ = cmd.Process.Kill()
		}
		// Take the tail FIRST: it is the only account of this failure anyone
		// gets. Then drop the file, because the session id that would have
		// named it only ever arrives with the rendezvous entry this launch did
		// not get, so nothing will ever read it again (kata dd8d).
		tail := dlog.tail(daemonLaunchOutputLimit)
		failure := launchFailureError(launchFailurePrefix("daemon spawn", err), err, tail)
		// A caller that gave up on the launch did not see a harness failure; only
		// the rendezvous deadline stopping a worker still negotiating is one.
		var d acpdiag.Diagnostic
		var ok bool
		if ctx.Err() == nil {
			d, ok = recordLaunchDiagnostic(hubLog, diagnosticFile, acpdiag.RecordTimedOutLaunchFile)
		}
		dlog.removeIfPending()
		return rendezvous.Entry{}, acplaunch.WithDiagnostic(failure, d, ok)
	}
	dlog.adopt(entry.SessionID)
	_, _ = io.WriteString(hubLog, daemonSpawnBanner(entry.SessionID, entry.PID, dlog.path))
	return entry, nil
}

// recordLaunchDiagnostic records the diagnostic a failed worker left in path,
// using record, and notes it in the hub log. It never changes the launch's
// outcome and never removes path: the caller owns the file. A launch with no
// file, or a worker that wrote nothing, is a no-op. The log lines carry the
// profile id, class, step and exit code only, never harness output. It returns
// the diagnostic so the caller can attach it to the launch's error, including
// one the worker saved that the host could not record.
func recordLaunchDiagnostic(hubLog io.Writer, path string, record func(root, path string) (acpdiag.Diagnostic, bool, error)) (acpdiag.Diagnostic, bool) {
	if path == "" {
		return acpdiag.Diagnostic{}, false
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		_, _ = io.WriteString(hubLog, hubLogLine("harness diagnostic not recorded: %v", err))
		return acpdiag.Diagnostic{}, false
	}
	d, ok, err := record(root, path)
	if err != nil {
		_, _ = io.WriteString(hubLog, hubLogLine("harness diagnostic id=%s not recorded: %v", d.ID, err))
		return d, ok
	}
	if ok {
		_, _ = io.WriteString(hubLog, hubLogLine("harness diagnostic id=%s class=%s step=%s exit=%d", d.ID, d.Class, d.Step, d.Exit.Code))
	}
	return d, ok
}

// WaitOption configures waitForRendezvousOrExit.
type WaitOption func(*waitConfig)

type waitConfig struct {
	startedAfter time.Time
}

// resumeRendezvousTimeout is the hub-side bound on a resume's rendezvous
// wait. A resumed daemon restores its session's durable state before it can
// listen and register, so the wait must cover the whole restore, not just
// process startup; it mirrors the web client's own RESUME_REQUEST_TIMEOUT_MS
// (10m), and bounds callers with no deadline of their own. A var so tests can
// shrink it.
var resumeRendezvousTimeout = 10 * time.Minute

// spawnStopGrace bounds how long a worker that missed its rendezvous gets to
// finish its own teardown after the hub cancels it: an ACP worker's teardown
// ends the harness process group and retires its claim, and a worker that
// answers cancellation needs well under its harness close limit to do so.
const spawnStopGrace = 5 * time.Second

// withRendezvousTimeout applies the production startup budget when it is
// positive. A non-positive timeout leaves the caller's context as the only
// bound, which lets deterministic host-process tests await the rendezvous edge
// itself instead of turning an arbitrary duration into their behavior oracle.
func withRendezvousTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

// WithStartedAfter rejects rendezvous entries whose StartedAt is on or
// before t. Use this to defend against a recycled PID matching a stale
// entry from a previously-crashed daemon.
func WithStartedAfter(t time.Time) WaitOption {
	return func(c *waitConfig) { c.startedAfter = t }
}

// resumeChild is the process-launch boundary. The launcher retains the exact
// child's kill/wait handles; cancellation never rediscovers a PID to signal.
type resumeChild struct {
	pid  int
	kill func() error
	wait func() error
}

func startResumeCommand(cmd *exec.Cmd) (resumeChild, error) {
	if err := cmd.Start(); err != nil {
		return resumeChild{}, err
	}
	return resumeChild{pid: cmd.Process.Pid, kill: cmd.Process.Kill, wait: cmd.Wait}, nil
}

// resumeCleanupError is separate from the original launch failure so a Stop
// waiting on Resume can refuse to claim cleanup while preserving both causes.
type resumeCleanupError struct{ cause error }

func (e *resumeCleanupError) Error() string {
	return "resume child cleanup is unconfirmed: " + e.cause.Error()
}
func (e *resumeCleanupError) Unwrap() error { return e.cause }

func reapResumeChild(child resumeChild, reaped <-chan struct{}, active *hubcore.ActiveResume) error {
	if err := child.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		if active != nil {
			// The kill handle must outlive the launcher, which is about to
			// return: retaining it on the active lifetime lets the stop that
			// drains this Resume retry the kill until the child is confirmed
			// reaped, instead of stranding a live child no later action can
			// address behind the retained cleanup error.
			active.RetainChildCleanup(child.kill)
		}
		select {
		case <-reaped:
			return nil
		default:
			return &resumeCleanupError{cause: err}
		}
	}
	// Only the original waiter reads Wait. Even when rendezvous waiting already
	// consumed its exit result, this closed channel still proves reaping ended.
	<-reaped
	return nil
}

// resumeDaemon launches `evener serve --resume <sessionID>` and waits for
// rendezvous. Returns the resumed daemon's rendezvous Entry.
//
// Note: resume PRESERVES the existing session_id. The daemon restores via
// RestoreSessionFromMetaWithConfig, which keeps the persisted meta.ID
// (immutable across restart), so the returned Entry.SessionID is the same
// id the session had before it exited. (A fresh session_id is minted only
// by /clear, which is a distinct operation.) hubLog is the hub's own stderr
// in production.
func resumeDaemon(ctx context.Context, evenerBinary, runDir string, req hubcore.ResumeRequest, timeout time.Duration, hubLog io.Writer) (rendezvous.Entry, error) {
	return resumeDaemonWithProviderConfig(ctx, evenerBinary, runDir, req, timeout, hubLog, nil)
}

func resumeDaemonWithProviderConfig(ctx context.Context, evenerBinary, runDir string, req hubcore.ResumeRequest, timeout time.Duration, hubLog io.Writer, providerConfig *childProviderConfig) (entry rendezvous.Entry, launchErr error) {
	claim := req.PendingLaunch
	if claim != nil {
		// Whichever path owns the child when this returns settles the claim:
		// this launch, or a detached supervisor that took it over.
		defer func() {
			if !claim.Detached() {
				claim.Settle(entry, launchErr)
			}
		}()
	}
	if evenerBinary == "" {
		evenerBinary = "evener"
	}
	args := buildResumeArgs(req)
	// NOT CommandContext: the resumed daemon must outlive this call's ctx (it
	// runs independently until killed or sent /shutdown). ctx scopes only the
	// rendezvous wait below; on timeout we kill the process explicitly.
	cmd := daemonProcessCommand(evenerBinary, args, req.Env)
	cmd.SysProcAttr = daemonSysProcAttr()
	// A resume keeps its session's id, so it keeps — and appends to — that
	// session's own log.
	dlog, err := openDaemonLog(runDir, req.SessionID)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	dlog.attach(cmd)
	startedAt := time.Now()
	if err := ctx.Err(); err != nil {
		dlog.close()
		dlog.removeIfUncommitted()
		failure := errors.Join(rendezvousWaitError(ctx), err)
		return rendezvous.Entry{}, launchFailureError(launchFailurePrefix("resume", failure), failure, "")
	}
	if req.ActiveResume != nil {
		if err := req.ActiveResume.BeforeLaunch(); err != nil {
			dlog.close()
			dlog.removeIfUncommitted()
			return rendezvous.Entry{}, fmt.Errorf("prepare resume ownership: %w", err)
		}
	}
	child, err := startDaemonWithNice(req.Resolved.DaemonNice, hubLog, func() (resumeChild, int, error) {
		child, err := startResumeChild(cmd)
		if err != nil {
			return resumeChild{}, 0, err
		}
		return child, child.pid, nil
	})
	if err != nil {
		dlog.close()
		dlog.removeIfUncommitted()
		if req.ActiveResume != nil {
			req.ActiveResume.ChildReaped()
			if cleanupErr := req.ActiveResume.LaunchFinished(true, nil); cleanupErr != nil {
				err = errors.Join(err, &resumeCleanupError{cause: cleanupErr})
			}
		}
		return rendezvous.Entry{}, fmt.Errorf("start daemon: %w", err)
	}
	_, _ = io.WriteString(hubLog, daemonLaunchBanner(child.pid))
	cleanupProvider := providerConfig.transferToChild()
	// The child holds its own descriptor from here on.
	dlog.close()
	exited := make(chan error, 1)
	reaped := make(chan struct{})
	activeResume := req.ActiveResume
	go func() {
		err := child.wait()
		cleanupProvider()
		exited <- err
		if activeResume != nil {
			activeResume.ChildReaped()
		}
		close(reaped)
	}()
	finishLaunch := func(failed bool, cleanupErr error) error {
		if req.ActiveResume != nil {
			if err := req.ActiveResume.LaunchFinished(failed, cleanupErr); err != nil {
				// LaunchFinished already classifies a retained cleanup
				// failure; wrap only an unclassified one so the "cleanup is
				// unconfirmed" text is not duplicated.
				if cleanup, ok := errors.AsType[*resumeCleanupError](err); ok {
					return cleanup
				}
				return &resumeCleanupError{cause: err}
			}
			return nil
		}
		return cleanupErr
	}
	if req.CompletionOwned {
		// A completion-owned resume answers to its caller's lifecycle, but the
		// rendezvous wait still gets a hub-side bound: the web client caps its
		// own wait at RESUME_REQUEST_TIMEOUT_MS (10m), and a client without a
		// deadline must not hold the session's ownership aliases forever while
		// each relay/isLive/workspace read degrades against the lock.
		timeout = resumeRendezvousTimeout
	}
	waitCtx, cancel := withRendezvousTimeout(ctx, timeout)
	defer cancel()
	if claim != nil {
		// Shutdown cancels the claim so this wait returns and reaps the child
		// instead of leaving the launcher parked for the rest of the budget.
		stop := context.AfterFunc(claim.Context(), cancel)
		defer stop()
	}
	entry, err = waitForRendezvousOrExit(waitCtx, runDir, child.pid, exited, WithStartedAfter(startedAt))
	if err != nil {
		if claim != nil && req.Caller != nil && errors.Is(err, errRendezvousCanceled) && req.Caller.Err() != nil && claim.Context().Err() == nil {
			// The caller walked away while its child was still restoring. Keep
			// the healthy child and its log: the claim hands both to a detached
			// supervisor, and a retry joins them instead of restarting the
			// restore from zero.
			claim.HandOff()
			_ = finishLaunch(false, nil)
			go superviseDetachedResume(claim, runDir, child, exited, reaped, dlog, hubLog, startedAt)
			return rendezvous.Entry{}, launchFailureError(launchFailurePrefix("resume", errResumeStillStarting), errResumeStillStarting, "")
		}
		err = errors.Join(err, finishLaunch(true, reapResumeChild(child, reaped, activeResume)))
		tail := dlog.tail(daemonLaunchOutputLimit)
		failure := launchFailureError(launchFailurePrefix("resume", err), err, tail)
		dlog.removeIfUncommitted()
		return rendezvous.Entry{}, failure
	}
	if err := dlog.promote(); err != nil {
		promotionErr := errors.Join(fmt.Errorf("promote daemon log: %w", err), finishLaunch(true, reapResumeChild(child, reaped, activeResume)))
		tail := dlog.tail(daemonLaunchOutputLimit)
		failure := launchFailureError(launchFailurePrefix("resume", promotionErr), promotionErr, tail)
		dlog.removeIfUncommitted()
		return rendezvous.Entry{}, failure
	}
	_ = finishLaunch(false, nil)
	_, _ = io.WriteString(hubLog, daemonSpawnBanner(entry.SessionID, entry.PID, dlog.path))
	return entry, nil
}

// superviseDetachedResume owns the restoring child whose caller stopped
// waiting. It runs without that caller's context: the claim's budget bounds the
// restore, a rendezvous publication ends it, and a child exit, the budget, or
// hub shutdown reaps the child. Settling the claim is what clears it from the
// resume locks and unblocks callers waiting to join.
func superviseDetachedResume(claim *hubcore.PendingLaunch, runDir string, child resumeChild, exited <-chan error, reaped <-chan struct{}, dlog *daemonLog, hubLog io.Writer, startedAt time.Time) {
	entry, err := waitForRendezvousOrExit(claim.Context(), runDir, child.pid, exited, WithStartedAfter(startedAt))
	if err == nil {
		if promoteErr := dlog.promote(); promoteErr != nil {
			err = fmt.Errorf("promote daemon log: %w", promoteErr)
		} else {
			_, _ = io.WriteString(hubLog, daemonSpawnBanner(entry.SessionID, entry.PID, dlog.path))
		}
	}
	if err != nil {
		err = errors.Join(err, reapResumeChild(child, reaped, nil))
		dlog.removeIfUncommitted()
		claim.Settle(rendezvous.Entry{}, err)
		return
	}
	claim.Settle(entry, nil)
}

// errRendezvousTimeout is the rendezvous wait running out of time, as opposed
// to the child dying first or the caller walking away. Those are the only
// three ways the wait fails, the operator's next move differs for each, and a
// caller that wants to say which one happened must not have to re-read the
// message to find out.
var errRendezvousTimeout = errors.New("timeout waiting for rendezvous")

// errRendezvousCanceled is the caller abandoning the launch before the daemon
// registered. The wait runs under the caller's context on both hub paths — the
// REST resume passes r.Context(), the RPC one the websocket connection's ctx —
// so a browser that navigates away, a dropped connection, or a keepalive that
// gives up ends the wait without the spawn timeout having elapsed (kata 0c3g).
//
// The text keeps "rendezvous" so a canceled launch stays inside
// diagnostic.HubFailureKeywords: it is still a hub failure whose honest
// recovery is to reconnect and re-issue, not a Evener fault with a session log
// to go read.
var errRendezvousCanceled = errors.New("request canceled before rendezvous")

// errExitedBeforeRendezvous is the launched daemon exiting before it
// registered, which ends the wait at once.
var errExitedBeforeRendezvous = errors.New("process exited before rendezvous")

// errResumeStillStarting is the fourth rendezvous outcome: the caller stopped
// waiting while its child was still alive and restoring. Unlike a cancel, the
// child was NOT reaped and the operator's next move is to retry and join it —
// the pending-launch claim keeps a retry from spawning a second child. The text
// keeps "rendezvous" so it stays inside diagnostic.HubFailureKeywords.
var errResumeStillStarting = errors.New("daemon still restoring before rendezvous")

// rendezvousWaitError says which way a done rendezvous-wait context ended.
// ctx.Err() separates the two outright, so nothing has to be inferred from
// timing: Canceled is the caller walking away, DeadlineExceeded is time
// genuinely running out — the spawn timeout a launch layers on, or a deadline
// the caller brought with it.
func rendezvousWaitError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return errRendezvousCanceled
	}
	return errRendezvousTimeout
}

// launchFailurePrefix labels a launch failure by what actually stopped it. A
// daemon that fails validation and exits in milliseconds is not a timeout, and
// neither is a caller who stopped waiting; calling either one a timeout sends
// an operator triaging it after a slow machine, a hung provider, or a
// too-short SpawnTimeout — none of which are involved (katas 42ck, 0c3g).
// Only the wait genuinely running out of time keeps the timeout label.
func launchFailurePrefix(action string, err error) string {
	switch {
	case errors.Is(err, errRendezvousTimeout):
		return action + " timed out"
	case errors.Is(err, errResumeStillStarting):
		return action + " still starting"
	case errors.Is(err, errRendezvousCanceled):
		return action + " canceled"
	default:
		return action + " failed"
	}
}

func launchFailureError(prefix string, err error, stderr string) error {
	detail := strings.TrimSpace(stderr)
	if detail == "" || strings.Contains(err.Error(), detail) {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	return fmt.Errorf("%s: %w: %s", prefix, err, detail)
}

func resolveEvenerStateDir(workDir, override string) (string, error) {
	return resolveEvenerStateDirWithStateHome(workDir, override, "")
}

func resolveEvenerLaunchStateDir(workDir string, env map[string]string) (string, error) {
	_, stateDir, err := resolveEvenerLaunchProjectStateDir(workDir, env)
	return stateDir, err
}

func resolveEvenerLaunchProjectStateDir(workDir string, env map[string]string) (identifier.Project, string, error) {
	if env == nil {
		return resolveEvenerStateDirWithProject(workDir, "", "")
	}
	return resolveEvenerStateDirWithProject(workDir, env[envvars.EVENERStateDir.Name], env[envvars.XDGStateHome.Name])
}

// resolveStateDirForProject derives state storage from an identity that was
// already resolved by the launch entry point. An explicit EVENER_STATE_DIR
// remains authoritative; the active working directory is intentionally unused
// in that case and is retained only for the direct-call fallback contract.
func resolveStateDirForProject(project identifier.Project, workDir string, env map[string]string) (string, error) {
	override := ""
	stateHome := ""
	if env != nil {
		override = env[envvars.EVENERStateDir.Name]
		stateHome = env[envvars.XDGStateHome.Name]
	}
	if strings.TrimSpace(override) != "" {
		return override, nil
	}
	if project.ID == "" {
		_, stateDir, err := resolveEvenerStateDirWithProject(workDir, override, stateHome)
		return stateDir, err
	}
	return agent.RuntimeDirForProjectWithStateHome(project, strings.TrimSpace(stateHome))
}

func resolveEvenerStateDirWithStateHome(workDir, override, stateHome string) (string, error) {
	_, stateDir, err := resolveEvenerStateDirWithProject(workDir, override, stateHome)
	return stateDir, err
}

func resolveEvenerStateDirWithProject(workDir, override, stateHome string) (identifier.Project, string, error) {
	if strings.TrimSpace(override) != "" {
		return identifier.Project{}, override, nil
	}
	wd := strings.TrimSpace(workDir)
	if wd == "" {
		if got, err := os.Getwd(); err == nil {
			wd = got
		}
	}
	// Key off the resolved main repo root, not the raw wd: for an origin-less
	// repo, spawning from a linked worktree must compute the same session
	// state dir as spawning from the main checkout. See
	// cmdutil.ResolveStateKeyDir and
	// docs/superpowers/specs/2026-07-02-native-worktree-tools-design.md §1.
	project, stateDir, err := agent.RuntimeDirWithStateHome(wd, "", strings.TrimSpace(stateHome))
	if err != nil {
		return identifier.Project{}, "", fmt.Errorf("resolve project state: %w", err)
	}
	return project, stateDir, nil
}

// validateProviderCredentials refuses a launch whose target has no
// credential the child could resolve, so the failure is a launch error the
// user can read rather than a 401 mid-session. A launch names a model, and
// the child resolves instance/model through that model's own row-merged
// transport — a row may override the auth scheme or header — so the gate
// judges that transport, not the per-instance listing (which describes the
// bare-name launch alone); with no model it judges the listing view. The
// judgment is structural for command expressions: the gate counts a
// command-bearing credential slot as present and never executes it — the
// child alone runs credential commands (the evaluation contract), so the
// preflight neither mints a second token nor blocks a launch on a
// transient command failure the child's retry would survive. The registry
// answers every part of it (spec §11.3): auth = none and optional-bearer
// need nothing, oauth-openai-codex is satisfied by the instance's OAuth
// record, gcp-adc by the ADC variable or file, and everything else by a
// resolved key or credential header — with the endpoint stop of §10
// already applied, so a gateway that inherits no vendor key is refused here.
//
// A nil registry or an empty provider name means there is nothing to check.
func validateProviderCredentials(provider, model string, reg *hubcore.ProviderRegistry) error {
	name := strings.ToLower(strings.TrimSpace(provider))
	if name == "" || reg == nil || reg.Get() == nil {
		return nil
	}
	r := reg.Get()
	if err := r.ProviderError(name); err != nil {
		return wireRefusal(appwire.HubLaunchError, err)
	}
	// The launch's model arrives as launchconfig materialized it:
	// provider-qualified (cmdutil.ModelRef.Qualified()). Strip this
	// instance's own prefix once, for the refusal message and the judgment
	// alike — ResolveGateCredential strips again, harmlessly.
	if ref := registry.ParseRef(model); strings.EqualFold(ref.Instance, name) {
		model = ref.Model
	}
	if r.HasInstance(name) {
		// The listing says the instance exists; the judgment is the gate's
		// own view of the launch — ResolveGateCredential handles the
		// provider-qualified model form, judges the model's transport, and
		// executes no command expression. A named model with a catalog row
		// the child refuses — disabled, or one that does not resolve — is
		// refused here too, before the spawn, with the model's own verdict
		// rather than a credential message for a launch that never happens.
		// An unlisted Codex id has no row to judge: the child owns that
		// verdict against the instance's live roster.
		res, err := r.ResolveGateCredential(name, model)
		if err != nil {
			return wireRefusal(appwire.HubLaunchError, err)
		}
		switch res.Transport.Auth {
		case registry.AuthNone, registry.AuthOptionalBearer:
			return nil
		}
		if res.Credential.Source != "none" {
			return nil
		}
		target := name
		if model != "" {
			target = name + "/" + model
		}
		return launchRefusal(&launchCredentialError{target: target, scheme: res.Transport.Auth, remedy: remedyInstanceCredential, warnings: res.Warnings})
	}
	// Not an instance: a curated implicit provider whose credential does not
	// resolve in this environment (spec §5.1), or a name nothing declares.
	if p, ok := r.Provider(name); ok && registry.BoolValue(p.Implicit) {
		// The judgment is the launch's own — the named model's row, or
		// the default row when the caller named none — resolved the way
		// the instance branch's gate resolves it, never executing a
		// command. Not the provider's model-less shape: a row override
		// that flips the scheme flips the remedy with it, or the gate
		// points at a credential the launch never reads. A named model
		// with a catalog row the child refuses is the preflight's own
		// refusal, before the spawn — not a bare-launch scheme to offer a
		// credential remedy against. An unlisted Codex id is left to the
		// child's live-roster resolution.
		res, err := r.ResolveGateCredential(name, model)
		if err != nil {
			return wireRefusal(appwire.HubLaunchError, err)
		}
		// The named launch's own judgment: its row's scheme and
		// credential. A row pinned to none or optional-bearer
		// launches with nothing to configure; a resolved credential
		// is satisfied; anything else takes the remediation for the
		// row's own scheme below.
		switch res.Transport.Auth {
		case registry.AuthNone, registry.AuthOptionalBearer:
			return nil
		}
		if res.Credential.Source != "none" {
			return nil
		}
		scheme := res.Transport.Auth
		// The Codex transport reads no key at all (spec §5.1), so its
		// api_key_env list is empty and the key advice below would name
		// nothing. Point at the flow that does configure it.
		if scheme == registry.AuthOAuthOpenAICodex {
			return launchRefusal(&launchCredentialError{target: name, scheme: scheme, remedy: remedyCodexLogin})
		}
		// The Copilot transport reads no key either: its credential is the
		// device-flow record, so point at that flow.
		if scheme == registry.AuthOAuthGitHubCopilot {
			return launchRefusal(&launchCredentialError{target: name, scheme: scheme, remedy: remedyCopilotLogin})
		}
		// gcp-adc reads no key either, and it can be unconfigured two ways
		// (spec §5.1). Hidden means the base URL did not resolve — the
		// registry says which variables this environment still owes it and
		// what is wrong with the ones it has. Otherwise the URL resolves and
		// it is the credential that did not.
		if scheme == registry.AuthGCPADC {
			if p.Hidden {
				unset, problems := r.UnresolvedBaseURL(name)
				return launchRefusal(&launchCredentialError{target: name, scheme: scheme, remedy: remedyConfigureProvider, unset: unset, problems: problems})
			}
			return launchRefusal(&launchCredentialError{target: name, scheme: scheme, remedy: remedyApplicationDefaultCredentials})
		}
		return launchRefusal(&launchCredentialError{target: name, scheme: scheme, remedy: remedyAPIKey, keyEnv: p.APIKeyEnv})
	}
	return launchRefusal(&launchCredentialError{target: name, remedy: remedyDeclareInstance})
}

// launchRemedy is what the spawn gate tells the user to do so a refused launch
// can run.
type launchRemedy uint8

const (
	// remedyInstanceCredential: the instance's credential does not resolve;
	// the registry's warnings say why.
	remedyInstanceCredential launchRemedy = iota + 1
	// remedyCodexLogin: sign the Codex instance in.
	remedyCodexLogin
	// remedyCopilotLogin: sign the Copilot instance in.
	remedyCopilotLogin
	// remedyConfigureProvider: the provider's base URL does not resolve, so
	// set the variables it still needs or fix the ones it has.
	remedyConfigureProvider
	// remedyApplicationDefaultCredentials: supply ADC or a stored credential
	// JSON.
	remedyApplicationDefaultCredentials
	// remedyAPIKey: store a key or export one of the provider's variables.
	remedyAPIKey
	// remedyDeclareInstance: nothing declares the name; author an entry.
	remedyDeclareInstance
)

// launchCredentialError is the spawn gate's refusal of a launch with no
// credential, or no configuration, it could run on.
type launchCredentialError struct {
	// target is the instance the launch names, or instance/model when it
	// names a model.
	target string
	// scheme is how the launch authenticates, when the gate resolved it.
	scheme string
	remedy launchRemedy
	// warnings is the registry's account of the missing credential, for
	// remedyInstanceCredential.
	warnings []string
	// unset and problems are the base-URL variables still unset and what is
	// wrong with the ones that are set, for remedyConfigureProvider.
	unset    []string
	problems []string
	// keyEnv is the variables a key can be exported in, for remedyAPIKey.
	keyEnv []string
}

func (e *launchCredentialError) Error() string {
	switch e.remedy {
	case remedyCodexLogin:
		return fmt.Sprintf("provider credentials missing for %s: run `evener openai login --instance %s`", e.target, e.target)
	case remedyCopilotLogin:
		return fmt.Sprintf("provider credentials missing for %s: run `evener github-copilot login --instance %s`", e.target, e.target)
	case remedyConfigureProvider:
		reasons := append([]string(nil), e.problems...)
		if len(e.unset) > 0 {
			reasons = append(reasons, "set "+strings.Join(e.unset, ", "))
		}
		return fmt.Sprintf("provider %s is not configured: %s", e.target, strings.Join(reasons, "; "))
	case remedyApplicationDefaultCredentials:
		return fmt.Sprintf("provider credentials missing for %s: it needs application-default credentials (run `gcloud auth application-default login` or set GOOGLE_APPLICATION_CREDENTIALS) or a stored credential JSON (evener/auth/credentialJson/set)", e.target)
	case remedyAPIKey:
		return fmt.Sprintf("provider credentials missing for %s: set a key via evener/auth/apiKey/set or export one of %s", e.target, strings.Join(e.keyEnv, ", "))
	case remedyDeclareInstance:
		return fmt.Sprintf("unknown instance %q: add a [providers.%s] entry to providers.toml", e.target, e.target)
	default:
		return fmt.Sprintf("provider credentials missing for %s: %s", e.target, strings.Join(e.warnings, "; "))
	}
}

// launchRefusal is the hub-launch refusal for err, keeping err in the chain.
func launchRefusal(err error) error {
	return wireRefusal(appwire.HubLaunchError, err)
}

func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range slices.Backward(env) {
		if rest, ok := strings.CutPrefix(entry, prefix); ok {
			return rest, true
		}
	}
	return "", false
}

func envToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range env {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		out[key] = value
	}
	return out
}

// launchCheckWaitError says which way a launch-check that never produced a
// verdict was stopped. Its context is done for two unrelated reasons — the
// evenerLaunchCheckTimeout budget elapsed, or the caller went away — and only the
// first is a timeout. Calling the second one sends an operator triaging it
// after a slow machine or a hung `evener launch-check`, when nothing was slow and
// nobody is waiting for the answer any more (kata zg02).
//
// The launch-check runs ahead of the rendezvous wait and carries its own
// budget, so this is the first place a mid-launch cancellation lands: the hub
// runs it under the caller's context on every path that reaches it, and both
// hub paths hand it a live request context — r.Context() on the REST resume,
// the websocket connection's ctx on the RPC one.
//
// ctx.Err() separates the two outright, the same way rendezvousWaitError does
// for the wait that follows: Canceled is the caller walking away,
// DeadlineExceeded is time genuinely running out — the hub's own budget, or a
// deadline the caller brought with it.
//
// Both stay an appwire.HubLaunchError, the discriminator the web client and the
// TUI notice panel read to headline the failure as a session that would not
// start. The label changes; the family of failure does not.
func launchCheckWaitError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return launchRefusal(errLaunchCheckCanceled)
	}
	return launchRefusal(errLaunchCheckTimedOut)
}

// The ways a launch-check can end without letting the launch go ahead.
var (
	errLaunchCheckCanceled = errors.New("evener launch-check canceled")
	errLaunchCheckTimedOut = errors.New("evener launch-check timed out")
	errLaunchCheckFailed   = errors.New("evener launch-check failed")
)

// runLaunchCheck runs a launch-check and returns its combined output, bounding
// the wait for its output pipe with evenerLaunchCheckWaitDelay. When that bound
// is what ended the wait but the check itself exited 0, the check answered: a
// child it left behind merely held the pipe open after the complete response
// was written, so it is not a failure of the check (see orphanpipe).
func runLaunchCheck(cmd *exec.Cmd) ([]byte, error) {
	cmd.WaitDelay = evenerLaunchCheckWaitDelay
	out, err := cmd.CombinedOutput()
	return out, orphanpipe.ChildErr(cmd, err)
}

// requiredLaunchFlag is the serve flag the hub passes on every spawn and
// resume (the api_log floor pins both directions), so every child binary
// must advertise it in launch-check's launch_flags before the hub will
// launch it: a pre-change evener would otherwise accept the protocol, then
// die on the unknown flag before writing its rendezvous record, surfacing
// as a misleading spawn timeout.
const requiredLaunchFlag = "api-log"

// errLaunchFlagUnadvertised refuses a child binary whose launch-check does not
// advertise requiredLaunchFlag.
var errLaunchFlagUnadvertised = errors.New("evener launch-check did not advertise the --" + requiredLaunchFlag + " flag")

// runEvenerLaunchCheck runs `evener launch-check` under the launch-check
// budget and returns its output. Any way the check ends without answering is
// already a hub launch refusal: stopped by the budget or the caller, or exited
// non-zero with its output (secrets redacted) as the diagnostic.
func runEvenerLaunchCheck(ctx context.Context, evenerBinary string, env []string, extraArgs ...string) ([]byte, error) {
	if evenerBinary == "" {
		evenerBinary = "evener"
	}
	checkCtx, cancel := context.WithTimeout(ctx, evenerLaunchCheckTimeout)
	defer cancel()
	args := append([]string{"launch-check", "--protocol", appwire.ProtocolVersion, "--json"}, extraArgs...)
	cmd := exec.CommandContext(checkCtx, evenerBinary, args...)
	cmd.Env = env
	out, err := runLaunchCheck(cmd)
	if checkCtx.Err() != nil {
		return nil, launchCheckWaitError(checkCtx)
	}
	if err != nil {
		msg := strings.TrimSpace(redactEnvSecrets(string(out), env))
		if msg == "" {
			msg = err.Error()
		}
		return nil, launchRefusal(fmt.Errorf("%w: %s", errLaunchCheckFailed, msg))
	}
	return out, nil
}

func validateEvenerLaunchContract(ctx context.Context, evenerBinary, model string, env []string) error {
	var extraArgs []string
	if strings.TrimSpace(model) != "" {
		extraArgs = []string{"--model", model}
	}
	out, err := runEvenerLaunchCheck(ctx, evenerBinary, env, extraArgs...)
	if err != nil {
		return err
	}
	var resp struct {
		Protocol    string   `json:"protocol"`
		LaunchFlags []string `json:"launch_flags"`
	}
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&resp); err != nil {
		return appwire.HubLaunchError("evener launch-check returned invalid response")
	}
	if resp.Protocol != appwire.ProtocolVersion {
		return appwire.HubLaunchError(fmt.Sprintf("evener launch-check protocol %q does not match Hub protocol %q", resp.Protocol, appwire.ProtocolVersion))
	}
	if !slices.Contains(resp.LaunchFlags, requiredLaunchFlag) {
		return launchRefusal(fmt.Errorf("%w: upgrade the evener binary the hub spawns", errLaunchFlagUnadvertised))
	}
	return nil
}

func listEvenerLaunchModelContract(ctx context.Context, evenerBinary string, env []string) (appwire.ModelListResponse, error) {
	out, err := runEvenerLaunchCheck(ctx, evenerBinary, env, "--models")
	if err != nil {
		return appwire.ModelListResponse{}, err
	}
	var resp struct {
		Protocol    string                        `json:"protocol"`
		Models      []appwire.ModelDescriptor     `json:"models"`
		Diagnostics []appwire.ModelListDiagnostic `json:"diagnostics"`
	}
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&resp); err != nil {
		return appwire.ModelListResponse{}, appwire.HubLaunchError("evener launch-check returned invalid response")
	}
	if resp.Protocol != appwire.ProtocolVersion {
		return appwire.ModelListResponse{}, appwire.HubLaunchError(fmt.Sprintf("evener launch-check protocol %q does not match Hub protocol %q", resp.Protocol, appwire.ProtocolVersion))
	}
	models := make([]appwire.ModelDescriptor, 0, len(resp.Models))
	for _, model := range resp.Models {
		provider := strings.TrimSpace(model.Provider)
		name := strings.TrimSpace(model.Model)
		if provider == "" || name == "" {
			continue
		}
		// The row is carried wholesale: the contract's model rows are
		// appwire.ModelDescriptor, additive and omitempty, so a capability the
		// child's contract states reaches the composer with no synchronized
		// field-by-field rebuild here (the drift behind 52315a95de). The
		// normalization this loop still owns is the trim and the empty-identity
		// skip; the decoded slices are the result's alone once resp goes away.
		model.Provider = provider
		model.Model = name
		models = append(models, model)
	}
	diagnostics := make([]appwire.ModelListDiagnostic, 0, len(resp.Diagnostics))
	for _, diag := range resp.Diagnostics {
		diag.Provider = strings.TrimSpace(diag.Provider)
		diag.Source = strings.TrimSpace(diag.Source)
		diag.Title = strings.TrimSpace(diag.Title)
		diag.Message = strings.TrimSpace(diag.Message)
		diag.Hint = strings.TrimSpace(diag.Hint)
		if diag.Message == "" {
			continue
		}
		diagnostics = append(diagnostics, diag)
	}
	return appwire.ModelListResponse{Data: models, Diagnostics: diagnostics}, nil
}

func redactEnvSecrets(text string, env []string) string {
	for key, value := range envToMap(env) {
		if !isSensitiveEnvKey(key) || len(value) < 8 {
			continue
		}
		text = strings.ReplaceAll(text, value, "[redacted]")
	}
	return text
}

func isSensitiveEnvKey(key string) bool {
	key = strings.ToUpper(key)
	return strings.Contains(key, "KEY") ||
		strings.Contains(key, "TOKEN") ||
		strings.Contains(key, "SECRET") ||
		strings.Contains(key, "PASSWORD") ||
		strings.Contains(key, "CREDENTIAL")
}

// waitForRendezvousOrExit polls runDir for a rendezvous Entry whose PID
// matches, returning when one appears, when the launched child exits first, or
// when ctx ends. It is the only rendezvous wait: a second, exported copy of
// this loop with no exited arm and no possible production caller was deleted,
// having twice drifted from this one (kata waf1).
//
// A nil exited channel never fires in the select below, which is how a caller
// with no child process to watch waits on the rendezvous file alone.
func waitForRendezvousOrExit(ctx context.Context, runDir string, pid int, exited <-chan error, opts ...WaitOption) (rendezvous.Entry, error) {
	cfg := waitConfig{}
	for _, o := range opts {
		o(&cfg)
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		entries, _ := listRendezvousForWait(runDir)
		for _, e := range entries {
			if e.PID != pid {
				continue
			}
			if !cfg.startedAfter.IsZero() && !e.StartedAt.After(cfg.startedAfter) {
				continue
			}
			return e, nil
		}
		select {
		case <-ctx.Done():
			return rendezvous.Entry{}, rendezvousWaitError(ctx)
		case err := <-exited:
			if err != nil {
				return rendezvous.Entry{}, fmt.Errorf("%w: %w", errExitedBeforeRendezvous, err)
			}
			return rendezvous.Entry{}, errExitedBeforeRendezvous
		case <-ticker.C:
		}
	}
}
