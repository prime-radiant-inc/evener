//go:build !unix

package schema

import (
	"errors"
	"os"
)

func tryWithTranscriptLock(*os.File, func() error) (bool, error) { return false, errors.ErrUnsupported }
