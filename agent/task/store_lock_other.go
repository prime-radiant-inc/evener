//go:build !unix

package task

import "github.com/spf13/afero"

// lockTaskStoreCrossProcess has no cross-process lock on this platform, so only
// the in-process taskFileWriter mutex serializes writers.
//
// This file covers every non-Unix GOOS, but none of them is a shipped target:
// .goreleaser.yml builds linux and darwin only (and darwin/ios satisfy the
// `unix` constraint), so the production hub never runs here. The fallback
// exists so the package keeps compiling on those GOOS with the Unix-only flock
// source correctly carved out; it is not a promise of cross-process
// coordination on a platform the product does not target. Windows is the one
// non-Unix GOOS the GOOS=windows build-tag discipline vet in CI compiles.
func lockTaskStoreCrossProcess(_ afero.Fs, _ string) (func(), error) {
	return func() {}, nil
}
