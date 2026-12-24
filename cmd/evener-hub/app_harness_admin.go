package hub

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpdiag/diagwire"
	"primeradiant.com/evener/internal/acpinstall"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/appserver"
)

// Each receiving hub owns its work. Closing a browser or a forwarding peer
// does not cancel a started operation or remove its receipt from inventory.
type harnessAdmin struct {
	cfg         hubcore.WebConfig
	stagingOnce sync.Once
	mu          sync.Mutex
	hashMu      sync.Mutex
	inspections map[string]*harnessInspection
	operations  map[string]appwire.HarnessOperation
	checks      map[string]harnessCheck
	piVersion   map[string]piVersionCacheEntry
}
type harnessCheck struct {
	opID, profile, result, agentVersion string
}
type piVersionCacheEntry struct {
	path    string
	info    os.FileInfo
	errText string
}

func harnessEntry(e acpprofile.InventoryEntry) appwire.HarnessEntry {
	r := appwire.HarnessEntry{ID: e.ID, Label: e.Label, BuiltIn: e.BuiltIn, Manual: e.Manual, Registered: e.Registered, Installed: e.Installed, ConfigPath: e.ConfigPath}
	r.LoginCommand = e.LoginCommand
	r.LaunchBlocked = e.LaunchBlocked
	r.Connector = e.Connector
	// A blocked Pi receipt can belong to a different connector than the recipe.
	if e.ID != "pi" || !e.LaunchBlocked {
		r.ConnectorVersion = e.ConnectorVersion
	}
	r.ConfiguredCommand = e.ConfiguredCommand
	r.Agent, r.AgentPath, r.AgentSource = e.Agent, e.AgentPath, e.AgentSource
	r.Leftover = e.Leftover
	r.MCPMode = e.MCPMode
	r.FullModeSupported = e.FullModeSupported
	r.Shadowed = diagwire.Candidates(e.Shadowed)
	r.Missing = diagwire.Missing(e.Missing)
	if recipe, ok := acpinstall.Describe(e.ID); ok && !e.Manual {
		r.Recipe = &appwire.HarnessRecipe{
			Packages: append([]string{}, recipe.Packages...), Versions: append([]string{}, recipe.Versions...),
			Sources: append([]string{}, recipe.Sources...), Supported: recipe.Supported, UnsupportedReason: recipe.UnsupportedReason,
		}
	}
	return r
}

func (h *harnessAdmin) list(ctx context.Context, _ appwire.EmptyParams) (appwire.HarnessInventoryResponse, error) {
	var result appwire.HarnessInventoryResponse
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		return result, appwire.Unavailable("Cannot locate the host state directory.")
	}
	h.stagingOnce.Do(func() {
		log := hubLogFor(h.cfg)
		go func() {
			if err := acpinstall.RecoverStaging(root); err != nil {
				log.Warn("Could not recover interrupted harness installs", "error", err)
			}
		}()
	})
	entries, err := acpprofile.Inventory(root)
	if err != nil {
		return result, appwire.Unavailable(errACPRegistryUnavailable.Error())
	}
	result.Host = h.cfg.LocalHostName
	if result.Host == "" {
		result.Host, _ = os.Hostname()
	}
	acct, err := user.Current()
	if err != nil {
		return result, appwire.Unavailable("Cannot identify the host account.")
	}
	result.Account = acct.Username
	result.Entries = make([]appwire.HarnessEntry, 0, len(entries))
	for _, entry := range entries {
		r := harnessEntry(entry)
		// An unreadable record leaves the row without a failure and logs
		// nothing: this runs on every poll, and `evener doctor harnesses` reports it.
		if d, found, err := acpdiag.Load(root, entry.ID); found && err == nil {
			w := diagwire.Wire(d.Summary())
			r.LastFailure = &w
		}
		h.recovery(root, entry.ManagedConnector, &r)
		h.mu.Lock()
		op, hasOp := h.operations[r.ID]
		check := h.checks[r.ID]
		h.mu.Unlock()
		if hasOp {
			r.Operation = &op
		}
		if r.Installed && r.Registered {
			r.TurnLoginRequired = entry.TurnLoginRequired
			if entry.Fingerprint == check.profile {
				if check.result != "" {
					r.Connection = check.result
				}
				r.AgentVersion = check.agentVersion
			}
		}
		if hasOp && op.ID == check.opID && r.Connection == "" {
			r.Operation = nil
		}
		r.FullModeError = h.piFullModeError(ctx, root, entry)
		result.Entries = append(result.Entries, r)
	}
	return result, nil
}

// piFullModeError reports a Pi CLI version-floor violation for a Pi row
// configured in full-tools mode, caching parsed/non-empty probes against the
// resolved binary identity so inventory polling does not spawn `pi --version`
// on every tick while canceled or failed probes are never cached.
func (h *harnessAdmin) piFullModeError(ctx context.Context, root string, entry acpprofile.InventoryEntry) string {
	if entry.MCPMode != acpprofile.MCPModeFull || (entry.ID != "pi" && entry.Agent != "pi") || entry.LaunchBlocked || entry.Missing != nil {
		return ""
	}
	var (
		piBin string
		env   []string
	)
	if profile, err := acpprofile.Lookup(root, entry.ID); err == nil {
		env = profile.Environment(os.Environ())
		if resolved, err := acpprofile.ResolvePiExecutable(env, profile, ""); err == nil {
			piBin = resolved
		}
	} else if entry.AgentPath != "" {
		env = acpprofile.Profile{ID: entry.ID, Agent: "pi"}.Environment(os.Environ())
		piBin = entry.AgentPath
	}
	if piBin == "" {
		return ""
	}
	cachePath := piBin
	if resolved, err := filepath.EvalSymlinks(piBin); err == nil {
		cachePath = resolved
	}
	fi, err := os.Stat(cachePath)
	if err != nil {
		return ""
	}
	h.mu.Lock()
	if cached, ok := h.piVersion[entry.ID]; ok &&
		cached.path == cachePath &&
		cached.info != nil &&
		os.SameFile(cached.info, fi) &&
		cached.info.ModTime().Equal(fi.ModTime()) &&
		cached.info.Size() == fi.Size() {
		h.mu.Unlock()
		return cached.errText
	}
	h.mu.Unlock()

	raw := acpprofile.ProbeExecutableVersion(ctx, piBin, env)
	if ctx.Err() != nil || raw == "" {
		return ""
	}
	errText := ""
	if supported, parsed := acpprofile.PiVersionSupportsFullMode(raw); parsed && !supported {
		errText = (&acpprofile.PiVersionUnsupportedError{
			Detected: raw,
			Minimum:  acpprofile.PiFullModeMinVersion,
		}).Error()
	}
	h.mu.Lock()
	if h.piVersion == nil {
		h.piVersion = make(map[string]piVersionCacheEntry)
	}
	h.piVersion[entry.ID] = piVersionCacheEntry{
		path:    cachePath,
		info:    fi,
		errText: errText,
	}
	h.mu.Unlock()
	return errText
}

func (h *harnessAdmin) setMode(_ context.Context, p appwire.HarnessSetModeParams) (appwire.HarnessSetModeResponse, error) {
	var result appwire.HarnessSetModeResponse
	if !acpprofile.ValidID(p.ID) {
		return result, appwire.InvalidParams("Not a harness id.")
	}
	if p.Mode != acpprofile.MCPModeTraditional && p.Mode != acpprofile.MCPModeFull {
		return result, appwire.InvalidParams("Mode must be \"traditional\" or \"full\".")
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		return result, appwire.Unavailable("Cannot locate the host state directory.")
	}
	h.mu.Lock()
	if op, ok := h.operations[p.ID]; ok && operationActive(op) {
		h.mu.Unlock()
		return result, appwire.HostBusyOperation(op.ID, "A harness action is running.")
	}
	h.mu.Unlock()
	if err := acpprofile.SetMCPMode(root, p.ID, p.Mode); err != nil {
		if errors.Is(err, acpprofile.ErrUnknownProfile) {
			return result, appwire.InvalidParams("Unknown harness id.")
		}
		if errors.Is(err, acpprofile.ErrFullModeUnsupported) {
			return result, appwire.InvalidParams("This harness does not support full-tools mode.")
		}
		return result, appwire.Unavailable(errACPRegistryUnavailable.Error())
	}
	h.mu.Lock()
	delete(h.piVersion, p.ID)
	h.mu.Unlock()
	result.ID = p.ID
	result.MCPMode = p.Mode
	return result, nil
}

// diagnostic answers from this host's own record. An unreadable record is
// reported without its bytes.
func (h *harnessAdmin) diagnostic(_ context.Context, p appwire.HarnessDiagnosticParams) (appwire.HarnessDiagnosticResponse, error) {
	var result appwire.HarnessDiagnosticResponse
	if !acpprofile.ValidID(p.ID) {
		return result, appwire.InvalidParams("Not a harness id.")
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		return result, appwire.Unavailable("Cannot locate the host state directory.")
	}
	d, found, err := acpdiag.Load(root, p.ID)
	if err != nil {
		return result, appwire.Unavailable("The recorded failure could not be read.")
	}
	if !found {
		return result, nil
	}
	w := diagwire.Wire(d)
	result.Diagnostic = &w
	result.Text = acpdiag.Render(d)
	return result, nil
}

func harnessActionAllowed(entry appwire.HarnessEntry, action string) bool {
	if entry.Inspecting && action != "disable" {
		return false
	}
	switch action {
	case "install":
		// Evener installs only the connector, so a present agent never hides
		// the button and a missing agent never makes the connector present.
		return !entry.Manual && !entry.RepairRequired && entry.Recipe != nil && entry.Recipe.Supported && entry.Connector == ""
	case "enable":
		return entry.BuiltIn && !entry.Manual && entry.Installed && !entry.Registered && !entry.RepairRequired
	case "disable":
		return !entry.Manual && entry.Registered
	case "check":
		return entry.RepairRequired || entry.Registered && entry.Installed
	case "remove":
		// Remove clears what Evener owns under the managed directory: a
		// connector publication, a damaged one, a pre-upgrade leftover, or a
		// repair that no other action can start.
		return !entry.Manual && (entry.Connector != "" || entry.LaunchBlocked || entry.Leftover || entry.RepairRequired)
	}
	return false
}

func (h *harnessAdmin) action(ctx context.Context, p appwire.HarnessActionParams) (appwire.HarnessActionResponse, error) {
	var result appwire.HarnessActionResponse
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		return result, appwire.Unavailable("Cannot locate the host state directory.")
	}
	entries, err := acpprofile.Inventory(root)
	if err != nil {
		return result, appwire.Unavailable(errACPRegistryUnavailable.Error())
	}
	unavailable := appwire.InvalidParams("This harness action is unavailable. Refresh the inventory.")
	if idx := slices.IndexFunc(entries, func(e acpprofile.InventoryEntry) bool { return e.ID == p.ID }); idx >= 0 {
		e := entries[idx]
		r := harnessEntry(e)
		h.recovery(root, e.ManagedConnector, &r)
		// Session meta lives on disk: read it before taking h.mu so inventory
		// never waits on these loads.
		live := p.Action == "remove" && h.liveHarness(p.ID)
		h.mu.Lock()
		defer h.mu.Unlock()
		if op, ok := h.operations[p.ID]; ok && operationActive(op) {
			if op.Action != p.Action {
				return result, appwire.HostBusyOperation(op.ID, "A harness action is running.")
			}
			result.Operation = op
			return result, nil
		}
		if !harnessActionAllowed(r, p.Action) {
			return result, unavailable
		}
		if live {
			return result, appwire.Conflict("Close the running harness session before removing its installation.")
		}
		op := appwire.HarnessOperation{ID: uuid.NewString(), Action: p.Action, Stage: "queued"}
		if h.operations == nil {
			h.operations = make(map[string]appwire.HarnessOperation)
		}
		h.operations[p.ID] = op
		if p.Action == "check" {
			delete(h.checks, p.ID)
		}
		result.Operation = op
		appserver.RunAfterResponseWritten(ctx, func() { go h.run(root, r, op) })
		return result, nil
	}
	return result, unavailable
}

// liveHarness reports whether a session the hub still owns runs harness id. It
// reads one roster publication and loads session meta without the roster lock;
// a session whose ownership cannot be confirmed counts as live, because removal
// must not delete a publication out from under a process it cannot identify.
func (h *harnessAdmin) liveHarness(id string) bool {
	if h.cfg.Roster == nil {
		return false
	}
	snap := h.cfg.Roster.Snapshot()
	for _, entry := range snap.Live {
		if entry.Crashed {
			// A retained record outlives its daemon: nothing is left to close.
			continue
		}
		if sessionOwnedByHarness(entry.StateDir, entry.SessionID, id) {
			return true
		}
		for _, child := range entry.RunningSubagentIDs {
			if sessionOwnedByHarness(entry.StateDir, child, id) {
				return true
			}
		}
	}
	for _, claim := range snap.Unconfirmed {
		if sessionOwnedByHarness(claim.StateDir, claim.SessionID, id) {
			return true
		}
	}
	return false
}

// sessionOwnedByHarness reports whether a session names harness id as its ACP
// harness. A meta the hub cannot read leaves ownership unconfirmed, and an
// unconfirmed owner counts as live.
func sessionOwnedByHarness(stateDir, sessionID, id string) bool {
	if stateDir == "" || sessionID == "" {
		return false
	}
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return meta.ACPHarness == id
}

// installHarness publishes a connector. Tests replace it to exercise an
// install that completes without reaching the network.
var installHarness = acpinstall.Install

// operationActive reports whether an operation still owns its harness: a
// queued or running stage, as opposed to a finished receipt.
func operationActive(op appwire.HarnessOperation) bool {
	return op.ID != "" && op.Stage != "failed" && op.Stage != "complete"
}

// Re-read manual overrides and PATH after dispatch; never overwrite an installation.
func installAvailableHarness(ctx context.Context, root, id string) error {
	entries, err := acpprofile.Inventory(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.ID == id && harnessActionAllowed(harnessEntry(entry), "install") {
			return installHarness(ctx, root, id)
		}
	}
	return appwire.InvalidParams("Installation is unavailable.")
}

// clearDiagnostic deletes the profile's latest failure record. A failure to
// delete is logged and never fails the action that triggered it.
func (h *harnessAdmin) clearDiagnostic(root, id string) {
	if err := acpdiag.Clear(root, id); err != nil {
		hubLogFor(h.cfg).Warn("Could not clear the harness diagnostic", "id", id, "error", err)
	}
}

func (h *harnessAdmin) run(root string, entry appwire.HarnessEntry, op appwire.HarnessOperation) {
	id := entry.ID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	stage := func(s string) {
		op.Stage = s
		h.mu.Lock()
		h.operations[id] = op
		h.mu.Unlock()
	}
	var err error
	switch op.Action {
	case "install":
		stage("installing")
		err = installAvailableHarness(ctx, root, id)
		// Install publishes the connector and stops there: registering the
		// harness is the operator's next act, once the agent and runtime are
		// in place.
		if err == nil {
			var complete bool
			complete, err = h.inspect(root, id, nil)
			if err == nil && !complete {
				err = appwire.Unavailable("Installation requires repair.")
			}
		}
	case "enable":
		stage("enabling")
		// Native recipes have no managed publication to inspect; the
		// profile's own PATH resolution decides whether they can launch.
		if entry.Recipe != nil {
			if _, err = h.inspect(root, id, nil); err != nil {
				break
			}
		}
		err = acpprofile.Enable(root, id)
	case "disable":
		stage("disabling")
		err = acpprofile.Disable(root, id)
		if err == nil {
			h.clearDiagnostic(root, id)
		}
	case "check":
		stage("checking")
		if entry.Recipe != nil {
			_, err = h.inspect(root, id, nil)
			if err != nil || !entry.Registered {
				break
			}
		}
		var p acpprofile.Profile
		p, err = acpprofile.Lookup(root, id)
		if err != nil {
			break
		}
		key := p.Fingerprint()
		outcome, diagnostic, record := probeResolvedHarness(ctx, h.cfg, p)
		log := hubLogFor(h.cfg)
		if outcome == "opened" {
			h.clearDiagnostic(root, id)
		} else if record {
			if recordErr := acpdiag.Record(root, diagnostic); recordErr != nil {
				log.Warn("Could not record the harness diagnostic", "id", id, "error", recordErr)
			} else {
				log.Info("Harness check failed", "id", id, "class", diagnostic.Class, "step", diagnostic.Step, "exit", diagnostic.Exit.Code)
			}
		}
		agentVersion := ""
		switch {
		case record:
			// The diagnostic already probed the version.
			agentVersion = diagnostic.AgentVersion
		case outcome == "opened" || outcome == "loginRequired":
			agentVersion = p.Version(ctx)
		}
		h.mu.Lock()
		if h.checks == nil {
			h.checks = make(map[string]harnessCheck)
		}
		h.checks[id] = harnessCheck{opID: op.ID, profile: key, result: outcome, agentVersion: agentVersion}
		h.mu.Unlock()
		if outcome != "opened" {
			err = appwire.Unavailable("Connection did not open.")
		}
	case "remove":
		stage("removing")
		// Inspections read the same bytes removal deletes; holding hashMu keeps
		// a concurrent verification off the half-removed tree.
		h.hashMu.Lock()
		err = acpinstall.Remove(root, id)
		h.hashMu.Unlock()
		if err == nil {
			h.mu.Lock()
			delete(h.inspections, id)
			delete(h.checks, id)
			h.mu.Unlock()
			h.clearDiagnostic(root, id)
		}
	}
	if err != nil {
		if op.Action == "install" {
			op.FailureReason = acpinstall.FailureReason(err)
		}
		op.FailedStage = op.Stage
		stage("failed")
		return
	}
	stage("complete")
}
