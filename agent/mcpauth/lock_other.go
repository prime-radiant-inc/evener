//go:build !unix

package mcpauth

import (
	"context"
	"os"
	"time"
)

// acquireTokenLockFile is a compile-only stub. Evener ships Linux and Darwin
// only; this file exists so the GOOS=windows cross-vet compiles. Without a
// kernel flock the cross-process guarantee does not exist on these platforms.
func acquireTokenLockFile(_ context.Context, _ string, _ time.Duration, _ func()) (func(), error) {
	return func() {}, nil
}

// acquireSharedLockFile is a compile-only stub for non-Unix builds.
func acquireSharedLockFile(_ context.Context, _ string, _ time.Duration, _ func()) (func(), error) {
	return func() {}, nil
}

// tryTokenLockFile is a compile-only stub for non-Unix builds.
func tryTokenLockFile(_ string) (func(), bool, error) {
	return func() {}, true, nil
}

func ownedByCurrentUser(_ os.FileInfo) bool {
	return true
}

func openReadOnlyNoFollow(path string) (*os.File, error) {
	return os.Open(path)
}

func isSymlinkOpenError(_ error) bool {
	return false
}
