package transcript

import (
	"errors"
	"fmt"
	"os"
)

// ErrIdleSourceMetadata identifies a source policy that prevents replacement.
var ErrIdleSourceMetadata = fmt.Errorf("unsupported transcript metadata: %w", errors.ErrUnsupported)

var errArchiveSourceChanged = errors.New("transcript source changed during staging")

// CopyReplacementMetadata checks a finished private stage against its source
// and copies the supported attributes. The caller must still sync the stage
// and hold both generations through publication.
func CopyReplacementMetadata(src, dst *os.File, source os.FileInfo) error {
	if err := prepareIdleMetadata(src, dst, source); err != nil {
		return err
	}
	if err := finishIdleMetadata(dst, source); err != nil {
		return err
	}
	return verifyIdleMetadata(src, dst, source)
}
