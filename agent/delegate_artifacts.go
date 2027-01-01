package agent

import (
	"os"
)

// advertiseArtifactsDir returns dir only while it still names an existing
// directory, and "" otherwise. A create result must never advertise a path a
// failure path already removed; this reconciles that invariant for every
// exit — construct, attach, adopt, or start-input failure — without each
// caller having to know which disposal ran. Lstat plus IsDir rejects a regular
// file or symlink, which is not a directory a delegate could write reports into.
func advertiseArtifactsDir(dir string) string {
	if dir == "" {
		return ""
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return ""
	}
	return dir
}
