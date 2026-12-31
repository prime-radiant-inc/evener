package registry

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"
	"weak"
)

//go:embed data/models.dev.json.gz
var embeddedSnapshotGZ []byte

//go:embed data/models.dev.meta.json
var embeddedMetaRaw []byte

// rawSnapshot holds an immutable decompressed copy of embeddedSnapshotGZ.
// Callers keep a strong reference only for the duration of a parse; once
// released, embeddedRawWeak lets GC reclaim the ~4.5 MiB buffer.
type rawSnapshot struct {
	data []byte
}

var (
	embeddedRawMu   sync.Mutex
	embeddedRawWeak weak.Pointer[rawSnapshot]
)

func getEmbeddedRaw() (*rawSnapshot, error) {
	embeddedRawMu.Lock()
	defer embeddedRawMu.Unlock()
	if snap := embeddedRawWeak.Value(); snap != nil {
		return snap, nil
	}
	raw, err := gunzip(embeddedSnapshotGZ)
	if err != nil {
		return nil, fmt.Errorf("embedded snapshot: %w", err)
	}
	snap := &rawSnapshot{data: raw}
	embeddedRawWeak = weak.Make(snap)
	return snap, nil
}

// Meta records when and with which ETag a models.dev snapshot was fetched
// (spec §5, §6.4). The runtime cache carries the same shape.
type Meta struct {
	FetchedAt time.Time `json:"fetched_at"`
	Etag      string    `json:"etag"`
	Source    string    `json:"source"`
}

// ParseMeta decodes a models.dev.meta.json document.
func ParseMeta(data []byte) (Meta, error) {
	var m Meta
	if err := json.Unmarshal(data, &m); err != nil {
		return Meta{}, fmt.Errorf("snapshot meta: %w", err)
	}
	return m, nil
}

// EmbeddedSnapshot returns the raw upstream JSON compiled into the binary and
// its fetch metadata (spec §5 layer 1).
func EmbeddedSnapshot() ([]byte, Meta, error) {
	raw, err := gunzip(embeddedSnapshotGZ)
	if err != nil {
		return nil, Meta{}, fmt.Errorf("embedded snapshot: %w", err)
	}
	meta, err := embeddedMeta()
	if err != nil {
		return nil, Meta{}, err
	}
	return raw, meta, nil
}

// embeddedMeta returns the fetch metadata of the compiled-in snapshot without
// decompressing its catalog body: a load that a newer runtime cache answers
// compares timestamps against it and never materializes the embedded catalog.
func embeddedMeta() (Meta, error) {
	return ParseMeta(embeddedMetaRaw)
}

const maxGunzipPrealloc = 64 << 20

func gunzip(data []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	var buf bytes.Buffer
	if len(data) >= 18 {
		if hint := int64(binary.LittleEndian.Uint32(data[len(data)-4:])); hint > 0 && hint <= maxGunzipPrealloc {
			buf.Grow(int(hint))
		}
	}
	if _, err := io.Copy(&buf, zr); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
