package transcript

import "errors"

// ErrNotRegularFile marks a transcript append target that is not a regular
// file. Opening a device, directory, FIFO, or socket for append is refused
// before any write.
var ErrNotRegularFile = errors.New("not a regular file")
