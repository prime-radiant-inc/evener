package hub

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/hubendpoint"
)

var configUserHomeDir = userdirs.HomeDir
var configReadFile = os.ReadFile

// HostConfig is one [[hosts]] entry: a controller's connection entry for a
// remote hub. Name is the source ID used in refs and URLs; SSH is the
// destination passed to ssh (component 04), and User overrides its user.
// EvenerPath and Roots are advisory inputs to components 04/05.
type HostConfig struct {
	Name string `toml:"name" json:"name"`
	SSH  string `toml:"ssh" json:"ssh"`
	// User, and every field below it, is optional: omitempty is what the
	// machine-managed hub.toml writer relies on so a rewrite never invents a
	// key the operator (or the dialog that added the host) did not set. It has
	// no effect on decoding.
	User string `toml:"user,omitempty" json:"user,omitempty"`
	// EvenerPath is the host binary's absolute path, when it is not on PATH.
	EvenerPath string `toml:"evener_path,omitempty" json:"evener_path,omitempty"`
	// ConfigPath is the host hub's hub.toml, when it is not at the default
	// location, so the bridge attaches with the host's own configuration.
	ConfigPath string `toml:"config_path,omitempty" json:"config_path,omitempty"`
	// Addr is a listener override only for explicitly authorized fresh bootstrap.
	// Existing service definitions and selected connection endpoints ignore it.
	Addr  string   `toml:"addr,omitempty" json:"addr,omitempty"`
	Roots []string `toml:"roots,omitempty" json:"roots,omitempty"`
	// KeyPath is the SSH private-key file for this host, when it is not the
	// user's ssh_config default. The machine-managed hub.toml stores it (the
	// UI's Add/Edit dialog collects it), so a UI-added host's key path
	// round-trips through a rewrite (registry spec 08 §6).
	KeyPath string `toml:"key_path,omitempty" json:"key_path,omitempty"`
}

// Config is the hub's runtime configuration loaded from hub.toml (see
// DefaultConfigPath).
type Config struct {
	Addr      string `toml:"addr"`
	PublicURL string `toml:"public_url"`
	// HubName is what the hub calls itself to clients. Unset or blank means
	// the computer's hostname (hubDisplayName).
	HubName     string `toml:"hub_name"`
	addrPresent bool   `toml:"-"`
	// removedKnobs names the retired keys the file still sets. They are
	// ignored; runMain warns about each one at boot.
	removedKnobs       []string      `toml:"-"`
	HubStateRoot       string        `toml:"hub_state_root"`
	StateGlob          string        `toml:"state_glob"`
	RunDir             string        `toml:"run_dir"`
	PastIndexDB        string        `toml:"past_index_db"`
	PastIndexRebuild   time.Duration `toml:"past_index_rebuild_interval"`
	SpawnTimeout       time.Duration `toml:"spawn_timeout"`
	PastResultsPerPage int           `toml:"past_results_per_page"`
	// NavigationCacheBytes bounds the navigation delta history: the newest
	// past representations the hub keeps so a client holding an older base
	// receives a delta instead of a full snapshot. Default
	// defaultNavigationCacheBytes (64 MiB); a value at or below zero is
	// floored back to it at load.
	NavigationCacheBytes int64        `toml:"navigation_cache_bytes"`
	Hosts                []HostConfig `toml:"hosts"`
	// Roots are the hub's own machine's project roots (hub.toml's top-level
	// `roots`), the same shape a [[hosts]] entry's roots take. They describe
	// the machine the hub itself runs on and are reported in ServerInfo, so a
	// client can show the hub's own machine's roots beside a host's. Blank
	// entries are dropped at load; an absent key means the machine has none.
	Roots []string `toml:"roots,omitempty"`

	// PluginAutoUpgrade is the global on/off switch for the background plugin
	// auto-upgrade daemon (design doc §9.1). Defaults to on: the meaningful
	// consent gate is the per-plugin `autoUpgrade` opt-in (SetAutoUpgrade) —
	// enabling that on an already-installed, git-backed plugin is the
	// standing consent for it to be upgraded unattended. This switch exists
	// as an operator-level kill switch/tuning knob, not the primary gate; if
	// it defaulted off, flipping a plugin's auto-upgrade toggle in the web/TUI
	// would silently do nothing until hub.toml was also hand-edited.
	PluginAutoUpgrade bool `toml:"plugin_auto_upgrade"`
	// PluginAutoUpgradeInterval is how often the daemon refreshes marketplaces
	// and re-checks autoUpgrade-enabled plugins, plus once on hub start.
	PluginAutoUpgradeInterval time.Duration `toml:"plugin_auto_upgrade_interval"`
	// DaemonIdleTimeout is how long a spawned daemon may sit continuously
	// idle before it retires itself. One hour by default; an explicit "0s"
	// disables automatic retirement and is NOT floored back to the default —
	// unlike the auto-upgrade interval, zero here is the documented kill
	// switch, not a panic risk. Negative values are rejected at load.
	DaemonIdleTimeout time.Duration `toml:"daemon_idle_timeout"`
	// DaemonNice is the Unix scheduling niceness (0..19, default 0) the hub
	// applies to every session daemon it spawns or resumes, and through it to
	// the shells and builds those daemons start. A non-zero value only raises
	// niceness, which needs no special privilege on Linux and macOS, so the
	// loader accepts exactly that range and refuses anything outside it.
	DaemonNice int `toml:"daemon_nice"`
	// PeerMessaging lets every session on this hub list the others and message
	// them. The hub enforces it; daemons learn it at launch so a session is not
	// offered tools the hub would refuse.
	PeerMessaging bool `toml:"peer_messaging"`
	// ResumeKilledSessionsOnBoot resumes, at boot, every session whose daemon died
	// with the previous hub instance — a supervised restart under systemd's default
	// KillMode=control-group, a machine freeze or a power loss stop them mid-turn —
	// and lets crashRestarter resume crashed sessions whose turn had already begun
	// running. Sessions that crashed with accepted input whose turn had not yet
	// begun start again without it (see crashRestarter); re-executing an
	// already-started turn requires this opt-in, as do sessions whose daemon ended
	// on SIGTERM and those with no input to run. While the knob is on the hub
	// records the sessions it believes live in a durable live-set, and a boot
	// resumes exactly the rows whose daemon it finds gone, so sessions that stopped
	// while a hub was watching are not recorded and force-stopped sessions are never
	// resurrected. Interrupted turns return through the ordinary resume path, and
	// what happens to one follows how the daemon died: a turn still running when a
	// hard kill took the daemon is reclaimed by the replacement daemon and continues
	// on its own, while a turn interrupted by the serving daemon's supervisor
	// SIGTERM is likewise preserved for the replacement daemon to reclaim and
	// continue; an explicit Stop still settles the turn as cleanly interrupted.
	// Opt-in and default false: an unattended resume of an interrupted turn can
	// repeat a side-effectful tool call whose external effect already happened
	// (docs/automation.md, "Handle completion, cancellation and retries"), so each
	// hub chooses that trade for itself. The live-set is recorded only while the
	// knob is on, and a boot with the knob off discards it, so sessions that
	// stopped before the knob was enabled are never resumed.
	ResumeKilledSessionsOnBoot bool `toml:"resume_killed_sessions_on_boot"`
	// APILog is the hub's default for durable API-request logging on the
	// evener serve daemons it spawns: true passes --api-log on, so every
	// provider request and response body is recorded to the session's
	// .api.jsonl. It is a floor, not a force: launch config layers that set
	// api_log explicitly (either direction) win over it. Defaults to false —
	// API-request logging is opt-in because its records are large.
	APILog bool `toml:"api_log"`
	// HostProbeTimeout is the owner-adjustable deadline for one
	// evener/host/running round trip (deploy pipeline 08b §6 step 2: the plan's
	// probe is "deadline-bounded with an explicit owner-adjustable probe
	// timeout"). It bounds the gate hold too: a hung remote holds no gate past
	// the probe window. Default DefaultHostProbeTimeout (10s); a value at or
	// below zero is floored back to the default at load, since an unset probe
	// deadline would let a hung remote hold the plan's gate.
	HostProbeTimeout time.Duration `toml:"host_probe_timeout"`
	// HostMinFreeSpaceBytes is the owner-adjustable minimum free space the
	// serving hub's running-health predicate requires on each durable state root
	// (deploy pipeline 08b §10). Below it the hub reports healthy: false without
	// running the state-root write probe. Default
	// DefaultHostMinFreeSpaceBytes (512 MiB); a value at or below zero is
	// floored back to the default at load, so a state root that is critically
	// full is never reported healthy by an unset knob.
	HostMinFreeSpaceBytes int64 `toml:"host_min_free_space_bytes"`
	// HostTombstoneRetention is the owner-set tombstone retention period
	// (registry spec 08 §15: "owner-set `tombstoneRetention` knob, default 7
	// days"): a tombstone past `removed_at + retention` is pruned from hub.toml
	// by the mutation-path atomic write and by boot, and omitted in memory by
	// `list` between those writes. Default DefaultHostTombstoneRetention; a
	// value at or below zero is floored back to the default at load.
	HostTombstoneRetention time.Duration `toml:"host_tombstone_retention"`
}

const (
	// maxDaemonNice is the lowest scheduling priority (the highest niceness) an
	// unprivileged hub can apply, and the top of the accepted daemon_nice range.
	maxDaemonNice = 19
	// DefaultHostProbeTimeout is the default deadline for one
	// evener/host/running round trip. Ten seconds is generous for a loopback
	// AppWire call proxied over the SSH bridge — the probe's own work is a
	// roster read, a free-space query, and one tiny state-root write — while
	// keeping the plan's gate hold bounded when a remote hangs.
	DefaultHostProbeTimeout = 10 * time.Second
	// DefaultHostMinFreeSpaceBytes is the default minimum free space the
	// running-health predicate requires on each durable state root. 512 MiB is
	// roughly the headroom a hub needs to keep writing session state and its
	// own durable stores without landing in a critically-full window, and it is
	// far above the size of any single probe write.
	DefaultHostMinFreeSpaceBytes int64 = 512 << 20
	// DefaultHostTombstoneRetention is the tombstone retention period spec 08
	// §15 names: seven days.
	DefaultHostTombstoneRetention = 7 * 24 * time.Hour
	// defaultNavigationCacheBytes is the default byte budget for the
	// navigation delta history (hub.toml navigation_cache_bytes).
	defaultNavigationCacheBytes int64 = 64 << 20
)

// removedKnobs are the keys that were once tunable. The host_* retention and
// pruning keys fold into one internal default policy (defaultHostRecordPolicy);
// status_poll_interval had no reader. A hub.toml that still sets one starts
// normally and warns.
var removedKnobs = []string{
	"status_poll_interval",
	"host_tombstone_max_rows",
	"host_tombstone_max_row_bytes",
	"host_tombstone_max_count",
	"host_tombstone_max_bytes",
	"host_operation_terminal_per_host",
	"host_operation_terminal_store_wide",
	"host_operation_store_max_bytes",
	"host_operation_terminal_max_age",
	"host_operation_tombstones_per_host",
	"host_superseded_receipt_max_count",
	"host_superseded_receipt_ttl",
	"host_pruned_receipt_max_count",
	"host_pruned_receipt_ttl",
	"host_keyless_audit_max_count",
	"host_keyless_audit_ttl",
	"host_remnant_cleared_max_count",
	"host_remnant_cleared_ttl",
	"host_remnant_recovery_max_count",
	"host_remnant_recovery_ttl",
	"host_remnant_attempt_max_count",
	"host_remnant_teardown_timeout",
	"host_remnant_escalation_age",
}

// DefaultConfig returns a Config populated with sensible defaults.
//
// HubStateRoot is empty when the state root cannot be resolved (no
// XDG_STATE_HOME and no home directory); LoadConfig reports that as an error
// rather than hand back a config with nowhere to keep state.
func DefaultConfig() Config {
	hubStateRoot, _ := DefaultHubStateRoot()
	return Config{
		Addr:                      "127.0.0.1:9180",
		HubStateRoot:              hubStateRoot,
		StateGlob:                 "",
		RunDir:                    "",
		PastIndexRebuild:          60 * time.Second,
		SpawnTimeout:              30 * time.Second,
		PastResultsPerPage:        50,
		NavigationCacheBytes:      defaultNavigationCacheBytes,
		PluginAutoUpgrade:         true,
		PluginAutoUpgradeInterval: 12 * time.Hour,
		DaemonIdleTimeout:         time.Hour,
		PeerMessaging:             true,
		HostProbeTimeout:          DefaultHostProbeTimeout,
		HostMinFreeSpaceBytes:     DefaultHostMinFreeSpaceBytes,
		HostTombstoneRetention:    DefaultHostTombstoneRetention,
	}
}

// DefaultHubStateRoot returns the hub's machine-generated state root
// (userdirs.StateRoot: $XDG_STATE_HOME/evener, or ~/.local/state/evener when
// XDG_STATE_HOME is unset). It holds the auth token, the past-session index,
// the deletion-fence store, the host lock, and the daemon rendezvous/log
// directory. It returns userdirs.ErrNoStateHome when neither XDG_STATE_HOME
// nor a home directory is available.
func DefaultHubStateRoot() (string, error) {
	return userdirs.StateRoot(envvars.XDGStateHome.Getenv(), configUserHomeDir)
}

// DefaultConfigPath returns the hub's optional config file:
// userdirs.DefaultConfigRoot()/hub.toml ($XDG_CONFIG_HOME/evener/hub.toml, or
// ~/.config/evener/hub.toml when XDG_CONFIG_HOME is unset). It is empty when
// no config root resolves: the hub then runs on its defaults.
func DefaultConfigPath() string {
	return userdirs.Subdir(userdirs.DefaultConfigRoot(), "hub.toml")
}

// DefaultStateGlob returns the project state roots indexed by the hub.
func DefaultStateGlob() (string, error) {
	root, err := DefaultHubStateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "projects", "*"), nil
}

// DefaultPastIndexDBPath returns DefaultHubStateRoot()/index.db.
func DefaultPastIndexDBPath() (string, error) {
	root, err := DefaultHubStateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "index.db"), nil
}

// sessionSearchDBPath returns the rebuildable session-search mirror for the
// durable past index. The suffix keeps one mirror per configured durable
// filename without reserving a directory that a durable file could occupy,
// and it cannot collide with message-search search.db under hub_state_root.
// The durable file keeps archive, favorites, pins, seen markers and peer
// identity; only the FTS mirror is derived.
func sessionSearchDBPath(pastIndexDB string) string {
	return pastIndexDB + ".session-search.db"
}

// LoadConfig reads path. A missing file returns DefaultConfig() and a nil
// error: that fallback is the implicit default-path contract
// (DefaultConfigPath), which a hub started without --config relies on. A file
// that exists but cannot be read or parsed is an error.
//
// An operator-named path must go through LoadConfigExplicit: silently
// defaulting a typo'd --config would start the hub against the wrong state
// root, address, and host list.
func LoadConfig(path string) (Config, error) {
	return loadConfig(path, false)
}

// LoadConfigExplicit reads a path an operator named (--config). Unlike
// LoadConfig, a missing file is an error naming the path rather than a silent
// DefaultConfig() fallback.
func LoadConfigExplicit(path string) (Config, error) {
	return loadConfig(path, true)
}

// loadConfigForCommandLine loads cfgPath the way the flag layer resolved it:
// explicit is true when the operator named the path with --config, which makes
// a missing file a startup refusal instead of a default.
func loadConfigForCommandLine(cfgPath string, explicit bool) (Config, error) {
	if explicit {
		return LoadConfigExplicit(cfgPath)
	}
	return LoadConfig(cfgPath)
}

func loadConfig(path string, explicit bool) (Config, error) {
	var cfg Config
	data, err := configReadFile(path)
	switch {
	case err == nil:
		cfg, err = decodeConfig(path, string(data))
	case errors.Is(err, os.ErrNotExist) && !explicit:
		cfg, err = DefaultConfig(), nil
	default:
		return DefaultConfig(), fmt.Errorf("read config %s: %w", path, err)
	}
	if err != nil {
		return cfg, err
	}
	if cfg.HubStateRoot == "" {
		if cfg.HubStateRoot, err = DefaultHubStateRoot(); err != nil {
			return cfg, fmt.Errorf("hub state root: %w", err)
		}
	}
	return cfg, nil
}

// decodeConfig decodes and validates one hub.toml document. loadConfig runs it
// on the file it read; the host-management surface's in-place rewrite runs it
// on the bytes it is about to write, so a hub.toml the hub writes is one the
// hub can read back at boot. name is the path the error messages name.
func decodeConfig(name, data string) (Config, error) {
	cfg := DefaultConfig()
	metadata, decodeErr := toml.Decode(data, &cfg)
	if decodeErr != nil {
		return cfg, fmt.Errorf("parse config %s: %w", name, decodeErr)
	}
	if metadata.IsDefined("mobile_base_url") {
		return cfg, &EndpointMigrationError{Retired: "mobile_base_url", Replacement: "public_url"}
	}
	for _, key := range []string{"codex_sources", "codex_launches"} {
		if metadata.IsDefined(key) {
			return cfg, fmt.Errorf("config section %q is no longer supported because Codex agent integration has been removed; remove it from hub.toml", key)
		}
	}
	cfg.addrPresent = metadata.IsDefined("addr")
	// DaemonIdleTimeout is a duration STRING. BurntSushi/toml decodes a bare
	// integer as a nanosecond count without error, so `daemon_idle_timeout =
	// 3600` (plausible shorthand for one hour) would silently arm a 3.6µs idle
	// deadline and churn retire/resume on every spawned daemon. Reject the
	// integer form instead of flooring it: the doc comment defines an explicit
	// "0s" as the deliberate kill switch, which flooring would rewrite. The
	// metadata's TOML type is the parser's own discriminator (verified against
	// BurntSushi/toml v1.6.0: bare integers report "Integer", quoted duration
	// strings report "String", an absent key reports "").
	if metadata.Type("daemon_idle_timeout") == "Integer" {
		return cfg, fmt.Errorf("daemon_idle_timeout %[1]w such as \"1h\" or \"0s\" (got the integer %[2]d, which TOML decodes as %[2]d nanoseconds)", errIntegerDuration, int64(cfg.DaemonIdleTimeout))
	}
	// The same footgun, same refusal: a bare integer is a nanosecond count, so
	// `host_probe_timeout = 10` (plausible shorthand for ten seconds) would arm
	// a 10ns deadline that fails every probe.
	if metadata.Type("host_probe_timeout") == "Integer" {
		return cfg, fmt.Errorf("host_probe_timeout %[1]w such as \"10s\" (got the integer %[2]d, which TOML decodes as %[2]d nanoseconds)", errIntegerDuration, int64(cfg.HostProbeTimeout))
	}
	// The same footgun, same refusal: `host_tombstone_retention = 7` would arm a
	// 7ns retention and prune every tombstone on the next write.
	if metadata.Type("host_tombstone_retention") == "Integer" {
		return cfg, fmt.Errorf("host_tombstone_retention %[1]w such as \"168h\" (got the integer %[2]d, which TOML decodes as %[2]d nanoseconds)", errIntegerDuration, int64(cfg.HostTombstoneRetention))
	}
	for _, key := range removedKnobs {
		if metadata.IsDefined(key) {
			cfg.removedKnobs = append(cfg.removedKnobs, key)
		}
	}
	applyConfigDefaults(&cfg)
	cfg.Roots = normalizeMachineRoots(cfg.Roots)
	if cfg.DaemonIdleTimeout < 0 {
		return cfg, fmt.Errorf("daemon_idle_timeout must not be negative (got %v)", cfg.DaemonIdleTimeout)
	}
	if cfg.DaemonNice < 0 || cfg.DaemonNice > maxDaemonNice {
		return cfg, fmt.Errorf("daemon_nice must be between 0 and %d (got %d)", maxDaemonNice, cfg.DaemonNice)
	}
	if err := validateHostConfigs(cfg.Hosts); err != nil {
		return cfg, fmt.Errorf("validate hosts: %w", err)
	}
	if err := validatePublicURL(cfg.PublicURL); err != nil {
		return cfg, &EndpointValidationError{Source: "config", Err: fmt.Errorf("validate public_url: %w", err)}
	}
	return cfg, nil
}

// The host-entry refusals spec 03 ("config_path / addr") assigns to
// validateHostConfigs. They are named sentinels so tests and callers can match
// them with errors.Is.
var (
	// ErrHostAddr marks a malformed fresh-bootstrap listener override.
	ErrHostAddr = errors.New("host addr unusable")
	// errIntegerDuration refuses a duration knob written as a bare integer,
	// which TOML decodes as a nanosecond count.
	errIntegerDuration = errors.New("must be a duration string")
)

// normalizeMachineRoots trims the hub's own machine roots and drops blank
// entries, so "no roots" has one canonical spelling (a nil slice) and a
// padded or blank line in hub.toml's `roots` never reaches ServerInfo.
func normalizeMachineRoots(roots []string) []string {
	var normalized []string
	for _, root := range roots {
		if trimmed := strings.TrimSpace(root); trimmed != "" {
			normalized = append(normalized, trimmed)
		}
	}
	return normalized
}

// validateHostConfigs normalizes and validates the [[hosts]] list by building a
// throwaway registry, so name grammar, duplicate names, reserved "local", the
// ".." rule, ssh presence, the user/ssh-user conflict, and empty roots are all
// checked by the single source of truth in hostreg. Each entry also runs
// validateHostEntry — including optional fresh-bootstrap listener intent, the same function the runtime add/update paths run — so a
// hub.toml entry and a UI-added entry are validated by one code path. No host
// is registered anywhere: this is pure validation.
//
// It rewrites hosts IN PLACE with the normalized values. hostreg trims before it
// stores, so validating a copy would let ssh = "  m4.local  " pass here and then
// reach consumers untrimmed — exactly the unresolvable-host hazard the registry
// normalization exists to prevent.
func validateHostConfigs(hosts []HostConfig) error {
	if len(hosts) == 0 {
		return nil
	}
	entries := make([]hostreg.Host, 0, len(hosts))
	for i, h := range hosts {
		entry := hostreg.Normalize(hostreg.Host{
			Name:       h.Name,
			SSH:        h.SSH,
			User:       h.User,
			EvenerPath: h.EvenerPath,
			ConfigPath: h.ConfigPath,
			Addr:       h.Addr,
			Roots:      h.Roots,
			KeyPath:    h.KeyPath,
		})
		if err := validateHostEntry(entry); err != nil {
			return err
		}
		hosts[i].SSH = entry.SSH
		hosts[i].Name = entry.Name
		hosts[i].User = entry.User
		hosts[i].EvenerPath = entry.EvenerPath
		hosts[i].ConfigPath = entry.ConfigPath
		hosts[i].Addr = entry.Addr
		hosts[i].Roots = entry.Roots
		hosts[i].KeyPath = entry.KeyPath
		entries = append(entries, entry)
	}
	_, err := hostreg.New(entries)
	return err
}

// validateHostEntry runs every entry check the host surfaces share: hostreg's
// own shape validation (name grammar, reserved name, ssh destination, user/ssh
// agreement, non-empty roots) plus optional bootstrap listener
// validation hub.toml loading applies (validateHostAddr). hub.toml loading and the
// runtime evener/host/add and evener/host/update paths all call it, so an entry
// one surface refuses can never be stored by another.
func validateHostEntry(entry hostreg.Host) error {
	if err := hostreg.ValidateEntry(entry); err != nil {
		return err
	}
	return validateHostAddr(entry)
}

// validateHostAddr validates optional fresh-bootstrap listener intent.
func validateHostAddr(entry hostreg.Host) error {
	if entry.Addr == "" {
		return nil
	}
	if _, err := hubendpoint.ParseListenAddr(entry.Addr); err != nil {
		return fmt.Errorf("%w: host %q %w", ErrHostAddr, entry.Name, err)
	}
	return nil
}

// validatePublicURL accepts only an HTTP(S) origin. The pairing endpoint
// appends the capability path and token itself, so a configured path or query
// would either be discarded or accidentally extend the public contract.
func validatePublicURL(raw string) error {
	if raw == "" {
		return nil
	}
	_, err := hubendpoint.ParseOrigin(raw)
	return err
}

func applyConfigDefaults(cfg *Config) {
	if cfg.PastIndexRebuild == 0 {
		cfg.PastIndexRebuild = 60 * time.Second
	}
	if cfg.SpawnTimeout == 0 {
		cfg.SpawnTimeout = 30 * time.Second
	}
	if cfg.PastResultsPerPage == 0 {
		cfg.PastResultsPerPage = 50
	}
	if cfg.NavigationCacheBytes <= 0 {
		cfg.NavigationCacheBytes = defaultNavigationCacheBytes
	}
	if cfg.HostProbeTimeout <= 0 {
		cfg.HostProbeTimeout = DefaultHostProbeTimeout
	}
	if cfg.HostMinFreeSpaceBytes <= 0 {
		cfg.HostMinFreeSpaceBytes = DefaultHostMinFreeSpaceBytes
	}
	if cfg.HostTombstoneRetention <= 0 {
		cfg.HostTombstoneRetention = DefaultHostTombstoneRetention
	}
	// time.NewTicker (app_plugin_autoupgrade.go) panics on d <= 0, and the
	// daemon is launched with a bare `go` (no recover), so a bad interval
	// would crash the whole hub. BurntSushi/toml happily parses a negative
	// duration string ("-1h" -> -1h, no error) and a bare integer as a
	// nanosecond count (12 -> 12ns, no error) — neither trips a `== 0` guard,
	// so this must be <= 0, not == 0. A positive-but-tiny value (that bare
	// `12`) would otherwise busy-loop the daemon, so it's also floored.
	if cfg.PluginAutoUpgradeInterval <= 0 {
		cfg.PluginAutoUpgradeInterval = 12 * time.Hour
	} else if cfg.PluginAutoUpgradeInterval < time.Minute {
		cfg.PluginAutoUpgradeInterval = time.Minute
	}
	// PluginAutoUpgrade is intentionally NOT defaulted here: it is a bool
	// whose zero value (false) is a legitimate explicit choice (an operator
	// opting out), indistinguishable at this point from "absent from the
	// file". DefaultConfig() already pre-populates true, and toml.Unmarshal
	// only overwrites keys actually present in the document, so an absent key
	// correctly leaves the true default and an explicit `false` correctly
	// sticks.
}
