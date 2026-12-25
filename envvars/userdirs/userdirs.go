// Package userdirs resolves Evener's user-level configuration and state
// paths.
package userdirs

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"runtime"

	"primeradiant.com/evener/envvars"
)

// ConfigHome resolves the XDG config home (the parent of the "evener" config
// root) from an XDG config base and a caller-supplied home-directory lookup.
// The result is absolute or empty: a relative XDG base is ignored, as the XDG
// Base Directory spec requires, and a failed, empty, or relative home
// produces an empty path, so no caller ever resolves user config against the
// process working directory.
func ConfigHome(xdgConfigHome string, userHomeDir func() (string, error)) string {
	if filepath.IsAbs(xdgConfigHome) {
		return xdgConfigHome
	}
	home, err := userHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".config")
}

// ConfigRoot resolves the Evener config root, ConfigHome's "evener"
// subdirectory. It is absolute or empty.
func ConfigRoot(xdgConfigHome string, userHomeDir func() (string, error)) string {
	return Subdir(ConfigHome(xdgConfigHome, userHomeDir), "evener")
}

// errNoHome reports that neither the environment nor the account database
// names a home directory.
var errNoHome = errors.New("no home directory: HOME is unset and the account database records none")

// HomeDir is the process user's home directory: LocalHomeFromLookup applied
// to the process environment.
func HomeDir() (string, error) {
	if home := LocalHomeFromLookup(os.LookupEnv); home != "" {
		return home, nil
	}
	return "", errNoHome
}

// LocalHomeFromLookup is the home directory a process started on this host
// under lookup's environment uses: the environment's home variable
// (HomeFromLookup) when it is set and not empty, else the home the account
// database records for the current user, so a daemon started without HOME
// still finds the user's own config and state. The result is absolute or
// empty: a relative home variable names no directory, so it yields none.
func LocalHomeFromLookup(lookup func(string) (string, bool)) string {
	if home := HomeFromLookup(runtime.GOOS, lookup); home != "" {
		if !filepath.IsAbs(home) {
			return ""
		}
		return home
	}
	account, err := user.Current()
	if err != nil || !filepath.IsAbs(account.HomeDir) {
		return ""
	}
	return account.HomeDir
}

// HomeVarName returns the environment variable name HomeFromLookup consults
// for goos.
func HomeVarName(goos string) string {
	switch goos {
	case "windows":
		return envvars.UserProfile.Name
	case "plan9":
		return "home"
	default:
		return envvars.Home.Name
	}
}

// HomeFromLookup resolves the home directory from a supplied environment
// lookup using os.UserHomeDir's GOOS rules: USERPROFILE on Windows, home on
// Plan 9, HOME elsewhere, and the /sdcard and / constants os.UserHomeDir
// returns on Android and iOS. Empty means unresolvable. Callers that hold an
// environment that is not the process's — a launch layer's overlay — resolve
// the home exactly where a consumer spawned under that environment would.
//
// It deliberately has no HOMEDRIVE/HOMEPATH arm: os.UserHomeDir has none, and
// the hub's old arm for those was the Windows drift #1012 removed.
func HomeFromLookup(goos string, lookup func(string) (string, bool)) string {
	if home, ok := lookup(HomeVarName(goos)); ok && home != "" {
		return home
	}
	switch goos {
	case "android":
		return "/sdcard"
	case "ios":
		return "/"
	}
	return ""
}

// ErrNoStateHome reports that neither XDG_STATE_HOME nor a home directory is
// available, so there is no honest place for Evener's state. Callers surface
// it rather than writing under a temporary or relative directory.
var ErrNoStateHome = errors.New("no state home: neither XDG_STATE_HOME nor a home directory is available")

// StateHome resolves the XDG state home (the parent of the "evener" state
// root) from an XDG state base and a caller-supplied home-directory lookup.
// The result is absolute: a relative XDG base is ignored, as the XDG Base
// Directory spec requires, and it returns ErrNoStateHome when the home lookup
// then fails or yields an empty or relative path.
func StateHome(xdgStateHome string, userHomeDir func() (string, error)) (string, error) {
	if filepath.IsAbs(xdgStateHome) {
		return xdgStateHome, nil
	}
	home, err := userHomeDir()
	if err != nil {
		return "", errors.Join(ErrNoStateHome, err)
	}
	if !filepath.IsAbs(home) {
		return "", ErrNoStateHome
	}
	return filepath.Join(home, ".local", "state"), nil
}

// StateRoot resolves Evener's machine-generated state root,
// <state home>/evener. See StateHome for the error contract.
func StateRoot(xdgStateHome string, userHomeDir func() (string, error)) (string, error) {
	base, err := StateHome(xdgStateHome, userHomeDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "evener"), nil
}

// Subdir derives a child directory or file from a config root. It preserves an
// unavailable root as unavailable instead of turning it into a relative path.
func Subdir(root, name string) string {
	if root == "" {
		return ""
	}
	return filepath.Join(root, name)
}

// PluginStore is Evener's plugin store under a config root.
func PluginStore(root string) string { return Subdir(root, "plugins") }

// The plugin store's directories of installed plugin files: copies fetched from
// marketplaces, and the plugins Evener bundles. The rest of the store is
// metadata (the registries and marketplace clones).
const (
	PluginCacheDirName   = "cache"
	PluginBundledDirName = "bundled"
)

// PluginContentDirs are the store's directories of installed plugin files.
func PluginContentDirs(store string) []string {
	return []string{Subdir(store, PluginCacheDirName), Subdir(store, PluginBundledDirName)}
}

// UserSkills is the user's own skills directory under a config root.
func UserSkills(root string) string { return Subdir(root, "skills") }

// DefaultConfigRoot resolves the user config root from the process environment.
func DefaultConfigRoot() string {
	return ConfigRoot(envvars.XDGConfigHome.Getenv(), HomeDir)
}

// DefaultStateHome resolves the XDG state home from the process environment.
func DefaultStateHome() (string, error) {
	return StateHome(envvars.XDGStateHome.Getenv(), HomeDir)
}

// DefaultStateRoot resolves the Evener state root from the process
// environment: $XDG_STATE_HOME/evener, or ~/.local/state/evener.
//
// It holds machine-generated, non-config state: the auth token, the past-
// session index, the hub lock, and the daemon rendezvous/log directory. It is
// the evener-wide counterpart to DefaultConfigRoot (user-editable config, e.g.
// providers.toml) and to agent.RuntimeDir (per-project session state, also
// under $XDG_STATE_HOME/evener). EVENER_STATE_DIR does NOT override this root:
// that variable is a per-invocation project/session state override, a
// different concept from this evener-wide root, and XDG_STATE_HOME is already
// the standard override for it.
func DefaultStateRoot() (string, error) {
	return StateRoot(envvars.XDGStateHome.Getenv(), HomeDir)
}

// StateHomeForBucketDir reports the XDG-style state home that a project
// bucket directory lives under, or "" when stateDir is not laid out as
// <stateHome>/evener/projects/<project-id>.
//
// The daemon runs every session with its state dir set to that bucket
// directory — what agent.RuntimeDir computes and what EVENER_STATE_DIR
// carries — so anything sweeping a whole state root from such a base must
// up-walk to the state home before it can see the sibling buckets. The two
// path components checked (evener, projects) are the runtime's own
// structural layout, not a bucket-naming assumption: any directory under
// <stateHome>/evener/projects is a bucket whatever its name looks like.
func StateHomeForBucketDir(stateDir string) string {
	// Clean first: a trailing separator defeats a Dir-based walk (Dir of
	// "…/b/" is "…/b", so Base would read the bucket's own name where the
	// walk expects "projects"). Cleaning here keeps every caller honest —
	// both the agent's and the doctor's sweeps spell the state dir, and
	// "--state-dir $DIR/" is a trivial spelling to hit.
	stateDir = filepath.Clean(stateDir)
	projects := filepath.Dir(stateDir)
	if filepath.Base(projects) != "projects" {
		return ""
	}
	evener := filepath.Dir(projects)
	if filepath.Base(evener) != "evener" {
		return ""
	}
	return filepath.Dir(evener)
}

// HomeRootFile is one file or directory that used to live directly under a
// legacy (~/.serf) or interim (~/.evener) home root, and the XDG root it
// belongs under in the final layout.
type HomeRootFile struct {
	Name  string // basename under the home root
	State bool   // true: XDG state root; false: XDG config root
	Kind  string // migration report label
}

// HomeRootFiles is the complete inventory of what ~/.serf and ~/.evener held.
// providers.toml/credentials.toml/hub.toml/launch.toml are user-editable
// configuration and move to the XDG config root; auth-token/index.db/hub.lock/
// run/deletions are machine-generated (or, for hub.lock and run,
// runtime-coordination) state and move to the XDG state root. evener-migrate
// moves these and the launch check uses the same list to decide whether a
// home root still holds unmigrated data, so both always agree on what
// "migrated" means.
var HomeRootFiles = []HomeRootFile{
	{Name: "providers.toml", Kind: "provider config"},
	{Name: "credentials.toml", Kind: "credentials"},
	{Name: "hub.toml", Kind: "hub config"},
	{Name: "launch.toml", Kind: "launch config"},
	{Name: HubTokenFileName, State: true, Kind: "hub auth token"},
	{Name: "index.db", State: true, Kind: "past-session index"},
	{Name: "hub.lock", State: true, Kind: "hub lock"},
	{Name: RendezvousDirName, State: true, Kind: "daemon rendezvous/log directory"},
	{Name: "deletions", State: true, Kind: "deletion-fence state"},
}
