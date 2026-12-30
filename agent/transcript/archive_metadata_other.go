//go:build !linux && !darwin

package transcript

import (
	"errors"
	"os"
)

func prepareIdleMetadata(*os.File, *os.File, os.FileInfo) error { return errors.ErrUnsupported }
func finishIdleMetadata(*os.File, os.FileInfo) error            { return errors.ErrUnsupported }
func verifyIdleMetadata(*os.File, *os.File, os.FileInfo) error  { return errors.ErrUnsupported }
func reserveIdleRestore(*os.File, int64) error                  { return errors.ErrUnsupported }
