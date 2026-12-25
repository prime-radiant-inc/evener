//go:build dst

package sim

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// undone says, in a program built with dstbuild -undo of a change to client
// code, where the changed client sources lie, and which patch they are for.
var undone string

// useUndone makes the client hosts bundle the changed sources. Without that,
// the clients of the checkout would run, which have the change in them.
func useUndone() error {
	work, patch, ok := strings.Cut(undone, "|")
	if !ok || os.Getenv("EVENER_SRC") != "" {
		return nil
	}
	src := filepath.Join(work, "src")
	if b, err := os.ReadFile(filepath.Join(src, "undone")); err != nil || string(b) != patch {
		return fmt.Errorf("the client sources that this program was built for are no longer in %s: build it again", src)
	}
	for name, value := range map[string]string{"EVENER_SRC": src, "DST_WEB_DIST": filepath.Join(work, "web"), "DST_EXPO_DIST": filepath.Join(work, "expo")} {
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	return nil
}
