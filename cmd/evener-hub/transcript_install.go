//go:build linux || darwin

package hub

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/internal/selfupdate"
)

// transcriptInstallReady is a point-in-time check. The hub and session runtime
// ship in one evener executable, so both must still name this process's image.
// Recheck before publication; this says nothing about already running sessions.
func transcriptInstallReady(web *WebServer) bool {
	if web == nil || errHubLaunchEntrypoint != nil || hubLaunchBinarySHA256 == "" ||
		!selfupdate.SupportsPlatform(runtime.GOOS, runtime.GOARCH) {
		return false
	}
	channel := buildinfo.BuildChannel()
	clean := buildinfo.GitDirty == "" || buildinfo.GitDirty == "false"
	if (channel != "release" && channel != "snapshot") || !clean ||
		len(buildinfo.GitSHA) < selfupdate.MinCurrentSHALen || strings.Trim(buildinfo.GitSHA, "0123456789abcdef") != "" {
		return false
	}
	spawner, ok := web.cfg.Spawner.(*HubSpawner)
	if !ok || spawner == nil || !filepath.IsAbs(spawner.EvenerBinary) {
		return false
	}
	// A link into any checkout can look like a custom share directory to the
	// updater. Require a known prefix and the complete published layout.
	prefix, bin, share := selfupdate.InstallDirsFromExecutable(hubLaunchEntrypoint)
	if !filepath.IsAbs(prefix) || share != hubLaunchShareBinDir || filepath.Base(hubLaunchEntrypoint) != "evener" {
		return false
	}

	// The initial installer need not create selfupdate's lock. Don't create it
	// as a side effect of a scan, or wait for an in-progress update.
	lockPath := filepath.Join(share, ".install.lock")
	lock, err := os.OpenFile(lockPath, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err == nil {
		defer func() { _ = lock.Close() }()
		info, err := lock.Stat()
		if err != nil || !info.Mode().IsRegular() || unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB) != nil {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}

	target := filepath.Join(share, "evener")
	entry := filepath.Join(bin, "evener")
	link, err := os.Lstat(entry)
	if err != nil || link.Mode()&os.ModeSymlink == 0 || !sameInstallTarget(target, entry) ||
		!sameInstallTarget(target, hubLaunchEntrypoint) || !sameInstallTarget(target, spawner.EvenerBinary) {
		return false
	}
	info, err := os.Lstat(target)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 || !runningHubImage(info) {
		return false
	}
	digest, err := launchBinaryDigest(target)
	if err != nil || digest != hubLaunchBinarySHA256 {
		return false
	}
	if lock == nil {
		_, err := os.Lstat(lockPath)
		return errors.Is(err, os.ErrNotExist)
	}
	return true
}
