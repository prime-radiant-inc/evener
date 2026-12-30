//go:build !linux && !darwin

package daemonprocess

import "os"

func privateFallbackRoot() string { return "" }

func isOwnerOnlyDir(string) bool { return false }

func ensurePrivateSocketRoot(string) error { return nil }

func acquirePrivateSocketLock(string) (*os.File, error) { return nil, nil }

func tryLockExistingFile(string) (*os.File, bool, bool) { return nil, false, false }

func releasePrivateSocketLock(*os.File) {}
