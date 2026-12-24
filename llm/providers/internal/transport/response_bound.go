package transport

import (
	"errors"
	"fmt"
	"io"
)

// ErrResponseTooLarge identifies a provider response that outgrew one of its
// size bounds.
var ErrResponseTooLarge = errors.New("provider response too large")

// maxStreamResponseBytes bounds the wire bytes of one streamed response, after
// decompression. The longest real stream is a reply at the largest
// output-token limit sent as one-token deltas of a few hundred bytes each,
// plus closing events that repeat the reply and any generated images: under
// about 100 MiB. The bound sits several times above that.
const maxStreamResponseBytes = 512 << 20

// BoundResponseBody reads body until it has delivered limit bytes, then fails
// with [ErrResponseTooLarge] if body holds any more. A body of exactly limit
// bytes ends at its own EOF.
func BoundResponseBody(body io.Reader, limit int64) io.Reader {
	return &boundedBody{body: body, remaining: limit, limit: limit}
}

type boundedBody struct {
	body      io.Reader
	remaining int64
	limit     int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.body.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("%w: exceeds %d bytes", ErrResponseTooLarge, b.limit)
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.body.Read(p)
	b.remaining -= int64(n)
	return n, err
}
