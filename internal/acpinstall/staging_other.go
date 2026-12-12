//go:build !unix

package acpinstall

import "errors"

func newStaging(parent string) (string, func(), error) {
	return "", nil, errors.New("unsupported installation platform")
}

func RecoverStaging(stateDir string) error { return nil }
