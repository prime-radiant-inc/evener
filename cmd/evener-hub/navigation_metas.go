package hub

import (
	"slices"
	"sync/atomic"

	"primeradiant.com/evener/agent/schema"
)

// navigationMetasCache shares one capture metas projection between captures
// whose past index and remote fetch have not moved. The projection is a pure
// function of the past index's generation and the remote fetch's generation,
// so an unchanged pair hands every reader the same immutable slice instead of
// rebuilding one schema.SessionMeta value per row on each capture tick. The
// published slice is clipped: a reader that appends allocates instead of
// writing into the shared backing array.
type navigationMetasCache struct {
	entry atomic.Pointer[navigationMetasEntry]
}

// navigationMetasEntry is one published projection and the generation pair it
// was projected from. Equal generations name the same installed past rows and
// the same remote snapshot, so equal generations imply an equal projection.
type navigationMetasEntry struct {
	pastGen   uint64
	remoteGen uint64
	metas     []schema.SessionMeta
}

// lookup returns the projection published for the generation pair, if any.
func (c *navigationMetasCache) lookup(pastGen, remoteGen uint64) ([]schema.SessionMeta, bool) {
	entry := c.entry.Load()
	if entry == nil || entry.pastGen != pastGen || entry.remoteGen != remoteGen {
		return nil, false
	}
	return entry.metas, true
}

// publish stores metas as the projection for the generation pair. The caller
// built the slice and hands it over unshared; readers treat the published
// slice as immutable.
func (c *navigationMetasCache) publish(pastGen, remoteGen uint64, metas []schema.SessionMeta) {
	c.entry.Store(&navigationMetasEntry{pastGen: pastGen, remoteGen: remoteGen, metas: slices.Clip(metas)})
}
