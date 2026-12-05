//go:build !linux && !darwin

package acpprofile

import (
	"errors"
	"os"
)

func lockRegistry(*os.File) error { return errors.New("ACP registry locking requires Linux or macOS") }
