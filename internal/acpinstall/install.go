// Package acpinstall installs pinned ACP distributions under the workspace host's state root.
package acpinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
)

type artifact struct{ name, version, url, sha256, member, format string }

// Recipe lists each component to disclose before installing it on this host.
type Recipe struct {
	Packages, Versions, Sources []string
	Supported                   bool
	UnsupportedReason           string
}

var catalogs = map[string]func(string, string, string) []artifact{
	"codex": openCodex, "pi": piClaude, "claude": piClaude,
}

func components(id string) []artifact { return catalogs[id](id, runtime.GOOS, runtime.GOARCH) }

// Connector names the catalog artifact that speaks ACP for an adapter recipe.
// Each catalog's first artifact is its connector entry point; a harness that
// speaks ACP natively has no connector.
func Connector(id string) (name, version string, ok bool) {
	if catalogs[id] == nil {
		return "", "", false
	}
	arts := components(id)
	if len(arts) == 0 {
		return "", "", false
	}
	return arts[0].name, arts[0].version, true
}

// ConnectorNeedsNode reports whether a connector's entry point runs on the
// operator's Node from PATH. codex-acp and pi-acp are Node programs;
// claude-agent-acp is a native binary.
func ConnectorNeedsNode(id string) bool {
	return id == "codex" || id == "pi"
}

func Describe(id string) (Recipe, bool) {
	return localPlatform.describe(id)
}

type platform struct {
	os, arch, root string
	loaderCache    loaderCache
}

var localPlatform = platform{os: runtime.GOOS, arch: runtime.GOARCH, root: "/"}

func (h *platform) describe(id string) (Recipe, bool) {
	if catalogs[id] == nil {
		return Recipe{}, false
	}
	var r Recipe
	arts := catalogs[id](id, h.os, h.arch)
	if id == "pi" && len(arts) > 0 {
		for _, p := range piAdapterPackages[1:] {
			arts = append(arts, piPackage(p))
		}
	}
	for _, a := range arts {
		r.Packages = append(r.Packages, a.name)
		r.Versions = append(r.Versions, a.version)
		r.Sources = append(r.Sources, a.url)
	}
	r.UnsupportedReason = h.prerequisite(context.Background(), id, true)
	r.Supported = len(arts) > 0 && r.UnsupportedReason == ""
	return r, true
}
func location(stateDir, id string) (string, error) {
	if catalogs[id] == nil {
		return "", errors.New("unknown ACP recipe")
	}
	parent, err := harnessDir(stateDir)
	return filepath.Join(parent, id), err
}

func harnessDir(stateDir string) (string, error) {
	if !filepath.IsAbs(stateDir) {
		return "", errors.New("expected absolute state root")
	}
	parent := filepath.Join(stateDir, "harnesses")
	st, err := os.Lstat(parent)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err == nil && !st.IsDir() {
		return "", errors.New("expected a managed harnesses directory")
	}
	return parent, nil
}

// Remove deletes the managed directory for id, whatever the catalog says: a
// native harness has no connector, but a pre-upgrade bundle may still occupy
// its directory. It keeps the same directory discipline as installation: a
// harnesses parent that is not a real directory is refused, and deletion stays
// rooted there so a symlinked child cannot redirect it. An absent publication
// is not an error.
func Remove(stateDir, id string) error {
	parent, err := harnessDir(stateDir)
	if err != nil {
		return err
	}
	dst := filepath.Join(parent, id)
	root, err := os.OpenRoot(parent)
	if errors.Is(err, fs.ErrNotExist) {
		damaged.Delete(dst)
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(id); err != nil {
		return err
	}
	damaged.Delete(dst)
	return nil
}

// Inspect verifies installed bytes without starting a vendor process. An absent
// installation returns false, nil; ambiguous files require manual inspection.
func Inspect(stateDir, id string) (bool, error) {
	dst, err := location(stateDir, id)
	if err != nil {
		return false, err
	}
	ok, err := inspect(dst, components(id))
	if err != nil {
		damaged.Store(dst, observedDamage(stateDir, id, err))
	} else {
		damaged.Delete(dst)
	}
	return ok, err
}

// Only failed inspections need another byte verification on the launch path.
// Concurrent readers share that retry; intact publications need only the
// bounded recipe executable check, including in a fresh session owner.
var damaged sync.Map // private publication path -> damage

type damage struct {
	unchanged func() bool
	recheck   func() bool
}

func observedDamage(root, id string, err error) damage {
	deadline := time.Now().Add(time.Second)
	return damage{func() bool {
		if err == nil {
			return false
		}
		// A changed or absent recorded file guards itself: its own bytes or
		// its own absence decide, so known damage stays blocked without
		// another byte walk until the file actually changes, and the one full
		// recheck that follows a real change re-records with fresh guards. A
		// missing recipe executable is guarded by the caller's own name
		// check: once the name returns, its bytes must be verified before the
		// publication is admitted again. Damage without a per-file guard — an
		// unreadable receipt, an unrecognized installation — keeps only the
		// brief window that shares concurrent rechecks.
		if changed, ok := errors.AsType[*changedFileError](err); ok {
			sum, e := fileDigest(changed.path)
			return e == nil && sum == changed.actual
		}
		if absent, ok := errors.AsType[*absentFileError](err); ok {
			_, e := os.Lstat(absent.path)
			return errors.Is(e, os.ErrNotExist)
		}
		_, missingExecutable := errors.AsType[missingBinaryError](err)
		return !missingExecutable && time.Now().Before(deadline)
	}, sync.OnceValue(func() bool {
		ok, _ := Inspect(root, id)
		return ok
	})}
}

type changedFileError struct {
	error
	path, actual string
}

func (f *changedFileError) Unwrap() error { return f.error }

// absentFileError names a recorded file the installation no longer carries.
type absentFileError struct {
	error
	path string
}

func (f *absentFileError) Unwrap() error { return f.error }

type missingBinaryError struct{ repair }

func (m missingBinaryError) Unwrap() error { return m.repair }

func LaunchBlocked(stateDir, id string) bool {
	if catalogs[id] == nil {
		// A harness that speaks ACP natively has no connector to block; a
		// managed directory left from before the split is a leftover.
		return false
	}
	dst, err := location(stateDir, id)
	if err != nil {
		return true
	}
	previous, known := damaged.Load(dst)
	if _, err := os.Lstat(filepath.Join(dst, "receipt.json")); errors.Is(err, os.ErrNotExist) && !known {
		return false // Operator-provided executable without an installer receipt.
	}
	for _, a := range components(id) {
		if _, err := exec.LookPath(filepath.Join(dst, "bin", a.name)); err != nil {
			if !known {
				damaged.LoadOrStore(dst, observedDamage(stateDir, id, nil))
			}
			return true
		}
	}
	// A first launch can arrive before Settings has ever inspected the
	// installation, and intact executable names do not make it launchable:
	// a receipt-recorded file the vendor needs at startup — the Pi adapter's
	// entrypoint — must still be present and readable by this account, or
	// the start dies mid-launch and the keyed draft stays blocked after the
	// file is restored. The check is the same readable recorded shape the
	// ambient scan compares.
	if RecordedFilesFingerprint(stateDir, id) == "" {
		return true
	}
	if !known {
		// A first launch can arrive before Settings has ever inspected the
		// installation, and the recorded shape above is stat-only, so a
		// pre-upgrade bundle still carrying its private-node launcher would
		// execute the bundled Node the connector split retired. The same
		// single-file comparison Inspect runs refuses that launcher before it
		// can execute and shares the recorded-damage guards, so the row routes
		// to repair; a launcher in the current PATH-based shape stays eligible
		// without a prior Settings visit.
		if err := verifyLauncher(filepath.Join(dst, "bin"), components(id)); err != nil {
			damaged.LoadOrStore(dst, observedDamage(stateDir, id, err))
			return true
		}
		return false
	}
	d := previous.(damage)
	if d.unchanged() {
		return true
	}
	return !d.recheck()
}

// Leftover reports managed files no current catalog component accounts for: a
// pre-upgrade receipt naming removed components, or any managed directory for
// a harness that speaks ACP natively. Leftovers are reported, never treated as
// damage and never removed automatically.
func Leftover(stateDir, id string) bool {
	parent, err := harnessDir(stateDir)
	if err != nil {
		return false
	}
	dst := filepath.Join(parent, id)
	if catalogs[id] == nil {
		_, err := os.Lstat(dst)
		return err == nil
	}
	sums, err := readReceipt(dst)
	if err != nil {
		return false
	}
	return removedReceipt(components(id), sums)
}

// Install publishes a complete installation or leaves the destination untouched.
func Install(ctx context.Context, stateDir, id string) error {
	return localPlatform.install(ctx, stateDir, id)
}

func (h *platform) install(ctx context.Context, stateDir, id string) error {
	dst, err := location(stateDir, id)
	if err != nil {
		return err
	}
	if err := RecoverStaging(stateDir); err != nil {
		return err
	}
	if reason := h.prerequisite(ctx, id, false); reason != "" {
		return errors.New(reason)
	}
	return install(ctx, dst, catalogs[id](id, h.os, h.arch))
}

func install(ctx context.Context, dst string, arts []artifact) error {
	if len(arts) == 0 {
		return errors.New("unsupported installation platform")
	}
	if ok, err := inspect(dst, arts); ok || err != nil {
		return err
	}
	parent := filepath.Dir(dst)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	work, release, err := newStaging(parent)
	if err != nil {
		return err
	}
	defer release()
	stage := filepath.Join(work, "stage")
	bin := filepath.Join(stage, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		return err
	}
	for _, a := range arts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.format == "npm-lock" {
			if err := installLockedPi(ctx, bin); err != nil {
				return fmt.Errorf("install %s: %w", a.name, err)
			}
			continue
		}
		archive := filepath.Join(work, a.sha256)
		if _, err := os.Stat(archive); errors.Is(err, os.ErrNotExist) {
			if err := download(ctx, a, archive); err != nil {
				return fmt.Errorf("download %s: %w", a.name, err)
			}
		}
		if err := extract(archive, bin, a); err != nil {
			return fmt.Errorf("extract %s: %w", a.name, err)
		}
	}
	sums, err := snapshot(bin, arts)
	if err != nil {
		return err
	}
	data, _ := json.Marshal(sums) // map[string]string is always JSON encodable.
	if err := fsatomic.Write(filepath.Join(stage, "receipt.json"), data, 0600); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// os.Rename will not replace an existing directory on supported platforms.
	if err := os.Rename(stage, dst); err != nil {
		return err
	}
	return fsatomic.SyncDir(parent)
}

type repair string

func (r repair) Error() string { return "verify component: " + string(r) }

// RepairComponent returns only names originating in a shipped recipe, never a path from disk.
func RepairComponent(err error) string {
	r, _ := errors.AsType[repair](err)
	return string(r)
}

func inspect(dst string, arts []artifact) (bool, error) {
	st, err := os.Lstat(dst)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.IsDir() || len(arts) == 0 {
		return false, errors.New("unrecognized installation")
	}
	bin := filepath.Join(dst, "bin")
	sums, err := readReceipt(dst)
	if err != nil {
		return false, err
	}
	got, err := snapshot(bin, arts)
	if err != nil {
		return false, err
	}
	if err := verifyLauncher(bin, arts); err != nil {
		return false, err
	}
	stale := removedReceipt(arts, sums)
	dropRemoved(sums, arts, stale)
	dropRemoved(got, arts, stale)
	for name, sum := range sums {
		if got[name] != sum {
			mismatch := fmt.Errorf("changed component: %s", name)
			for _, a := range arts {
				if name == a.name || (a.format == "npm-lock" && strings.HasPrefix(name, "node_modules/")) {
					mismatch = repair(a.name)
					break
				}
			}
			if !strings.HasPrefix(name, "@") {
				// Only a recorded file (never a component pin) carries the
				// per-file damage guard: present means changed, absent means gone.
				if actual, ok := got[name]; ok {
					mismatch = &changedFileError{mismatch, filepath.Join(bin, name), actual}
				} else {
					mismatch = &absentFileError{mismatch, filepath.Join(bin, name)}
				}
			}
			return false, mismatch
		}
	}
	if len(got) != len(sums) {
		// Every recorded name matched above, so the extra length is an
		// unrecorded file; guard on the first one's bytes like a change.
		for _, name := range slices.Sorted(maps.Keys(got)) {
			if _, known := sums[name]; !known {
				return false, &changedFileError{errors.New("unexpected installation files"), filepath.Join(bin, name), got[name]}
			}
		}
		return false, errors.New("unexpected installation files")
	}
	return true, nil
}

// verifyLauncher pins a connector whose executable bytes the installer writes
// rather than extracts. A pre-split Pi receipt matches its own private-node
// launcher, so only a comparison with the current shape finds it and routes
// the installation to repair.
func verifyLauncher(bin string, arts []artifact) error {
	if len(arts) == 0 || arts[0].format != "npm-lock" {
		return nil
	}
	path := filepath.Join(bin, arts[0].name)
	data, err := os.ReadFile(path)
	if err != nil {
		return &absentFileError{repair(arts[0].name), path}
	}
	if string(data) == piLauncher {
		return nil
	}
	return &changedFileError{repair(arts[0].name), path, fmt.Sprintf("%x", sha256.Sum256(data))}
}

// removedReceipt reports whether the receipt names a component the current
// catalog no longer ships. A pre-upgrade bundle keeps those on disk until an
// explicit removal, so their recorded files are inert rather than damage.
func removedReceipt(arts []artifact, sums map[string]string) bool {
	for name := range sums {
		if component, ok := strings.CutPrefix(name, "@"); ok && !ownedByCurrent("@"+component, arts) {
			return true
		}
	}
	return false
}

// ownedByCurrent reports whether a recorded name belongs to a component the
// current catalog still ships: its executable, its pin, a subtree it extracted,
// or its package. A pre-upgrade bundle recorded files no current component
// produces — the Pi tarball's own package tree at the bin root, a private Node —
// and those belong to none of these names.
func ownedByCurrent(name string, arts []artifact) bool {
	for _, a := range arts {
		if name == a.name || name == "@"+a.name || strings.HasPrefix(name, a.name+"/") || strings.HasPrefix(name, "node_modules/"+a.name+"/") {
			return true
		}
	}
	return false
}

// legacyReceiptName reports whether a recorded name belongs to a removed
// component once the receipt names one. Without a removed component every
// recorded file keeps its damage rule.
func legacyReceiptName(name string, arts []artifact, stale bool) bool {
	return stale && !ownedByCurrent(name, arts)
}

// dropRemoved deletes the names a stale receipt records for removed components.
func dropRemoved(names map[string]string, arts []artifact, stale bool) {
	if !stale {
		return
	}
	for name := range names {
		if legacyReceiptName(name, arts, stale) {
			delete(names, name)
		}
	}
}

func readReceipt(dst string) (map[string]string, error) {
	f, err := identifier.OpenRegularNoFollow(filepath.Join(dst, "receipt.json"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var sums map[string]string
	err = json.NewDecoder(io.LimitReader(f, 4<<20)).Decode(&sums)
	return sums, err
}

// RecordedFilesFingerprint summarizes an installation's recorded shape
// without hashing file contents or walking unrecorded directories: every
// receipt name with its size, change time and permission identity,
// concatenated in name order. Only Inspect establishes byte integrity; a
// changed fingerprint is the ambient hint that the bytes deserve another
// full verification, so an in-place edit or a permissions change on a
// recorded file is noticed without a byte walk on every poll. A recorded
// file this account cannot read is an unreadable shape: the vendor reads
// these files as the same account, so a launch that would die mid-start is
// refused at admission instead. An empty fingerprint never equals a
// readable one.
func RecordedFilesFingerprint(stateDir, id string) string {
	dst, err := location(stateDir, id)
	if err != nil {
		return ""
	}
	for _, dir := range []string{dst, filepath.Join(dst, "bin")} {
		if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
			return ""
		}
	}
	sums, err := readReceipt(dst)
	if err != nil {
		return ""
	}
	arts := components(id)
	stale := removedReceipt(arts, sums)
	dropRemoved(sums, arts, stale)
	for _, a := range arts {
		delete(sums, "@"+a.name)
	}
	bin, err := os.OpenRoot(filepath.Join(dst, "bin"))
	if err != nil {
		return ""
	}
	defer func() { _ = bin.Close() }()
	var shape strings.Builder
	for _, name := range slices.Sorted(maps.Keys(sums)) {
		st, err := bin.Lstat(name)
		if err != nil || !st.Mode().IsRegular() {
			return ""
		}
		f, err := bin.Open(name)
		if err != nil {
			return ""
		}
		_ = f.Close()
		_, _ = fmt.Fprintf(&shape, "%s|%d|%d|%#o\n", name, st.Size(), st.ModTime().UnixNano(), st.Mode().Perm())
	}
	return shape.String()
}

// snapshot records every shipped dependency, not just the entry point.
func snapshot(bin string, arts []artifact) (map[string]string, error) {
	if st, err := os.Lstat(bin); err != nil || !st.IsDir() {
		return nil, errors.New("expected an installed bin directory")
	}
	sums := map[string]string{}
	for _, a := range arts {
		if _, err := exec.LookPath(filepath.Join(bin, a.name)); err != nil {
			return nil, missingBinaryError{repair(a.name)}
		}
		sums["@"+a.name] = a.sha256
	}
	err := fs.WalkDir(os.DirFS(bin), ".", func(name string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			return nil
		}
		sums[name], err = fileDigest(filepath.Join(bin, name))
		return err
	})
	return sums, err
}

func fileDigest(path string) (string, error) {
	file, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	h := sha256.New()
	_, err = io.Copy(h, file)
	return hex.EncodeToString(h.Sum(nil)), err
}

const maxArtifact = 1 << 30

func closeOutput(f *os.File, result *error) {
	if err := f.Close(); *result == nil {
		*result = err
	}
}

var (
	errDownload  = errors.New("artifact download failed")
	errIntegrity = errors.New("archive integrity check failed")
)

// FailureReason classifies install errors for Settings without disclosing host or vendor details.
func FailureReason(err error) string {
	switch {
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "disk_full"
	case errors.Is(err, errIntegrity), RepairComponent(err) != "":
		return "verification"
	case errors.Is(err, errDownload):
		return "download"
	default:
		return "other"
	}
}

func download(ctx context.Context, a artifact, path string) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url, nil)
	if err != nil {
		return err
	}
	client := http.Client{Timeout: 10 * time.Minute}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errDownload, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: HTTP %d", errDownload, res.StatusCode)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer closeOutput(f, &err)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(res.Body, maxArtifact+1))
	if err != nil {
		if _, localWrite := errors.AsType[*os.PathError](err); localWrite {
			return err
		}
		return fmt.Errorf("%w: %w", errDownload, err)
	}
	if n > maxArtifact || hex.EncodeToString(h.Sum(nil)) != a.sha256 {
		return errIntegrity
	}
	return nil
}
