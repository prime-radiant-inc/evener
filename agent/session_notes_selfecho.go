package agent

import (
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/mutationstore"
)

// clientMutationSteeringOrigins reports the persisted steering provenance of
// every journal record that keeps one, keyed by client mutation id. A steering
// turn's own provenance is its kind, but a turn written before kinds were
// stamped kept none, and only the record of the mutation that wrote it can
// still say whether it was a notes update or an ordinary steer. The reader
// takes only stateMu and does not clone the journal: history escaping runs once
// per restore over every restored steering turn, and the journal can outgrow
// the rest of the snapshot. A record that kept neither field cannot decide
// anything and is left out, so the caller falls back to the turn's own kind and
// then the write-path text shape. Only the record stored under the client
// mutation id decides, and the id's spelling is not evidence of anything.
func clientMutationSteeringOrigins(store *mutationstore.Store) map[string]conversation.SteeringOrigin {
	if store == nil {
		return nil
	}
	var origins map[string]conversation.SteeringOrigin
	store.Read(func(snapshot *mutationstore.Snapshot) {
		for id := range snapshot.Journal {
			origin := conversation.SteeringOriginFromJournal(snapshot.Journal, id)
			if origin.Kind == "" && origin.Method == "" {
				continue
			}
			if origins == nil {
				origins = make(map[string]conversation.SteeringOrigin, len(snapshot.Journal))
			}
			origins[id] = origin
		}
	})
	return origins
}
