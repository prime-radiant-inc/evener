// Package activityquery owns bounded, resumable session activity walks. The
// caller serializes access to each index and supplies live observations.
package activityquery

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"slices"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/appwire"
)

const maxWalks = 128

type Key struct {
	At              string
	ID              string
	SourceSessionID string
}

func (key Key) compare(other Key) int {
	if c := cmp.Compare(key.At, other.At); c != 0 {
		return c
	}
	if c := cmp.Compare(key.ID, other.ID); c != 0 {
		return c
	}
	return cmp.Compare(key.SourceSessionID, other.SourceSessionID)
}

func (key Key) before(other Key) bool {
	return key.compare(other) < 0
}
func CreationKey(at time.Time, id string) Key {
	return Key{At: at.UTC().Format("2006-01-02T15:04:05.000000000Z"), ID: id}
}

type Token struct {
	Epoch     string
	SessionID string
	Resource  appwire.SessionActivityResource
	Scope     appwire.SessionActivityScope
	Walk      string
	After     Key
	Progress  uint64
}
type Walk struct {
	UnavailableSources map[string]bool
	Issues             []appwire.SessionActivityIssue
	cutoffs            map[string]int64
	highwater          Key
	Admission          uint64
	ready              bool
	Owners             []string
	SourcesReady       bool
	SourcePosition     int
}
type Index struct {
	RawBytes                uint64
	DelegatePending         []delegatestore.Event
	delegatePendingEnds     []int64
	delegatePendingComplete bool
	delegatePendingPosition int
	delegateSequence        uint64

	Epoch            string
	secret           [32]byte
	DelegateSource   Source
	DelegateCursor   delegatestore.PageCursor
	Delegates        delegatestore.State
	DelegateKeys     []Key
	DelegateOffsets  map[string]int64
	DelegateComplete bool
	Jobs             map[string]*JobIndex
	SummaryOwner     string
	walks            map[string]*Walk
	walkOrder        []string
	Progress         uint64
}

func randomID() string {
	var value [18]byte
	_, _ = rand.Read(value[:])
	return base64.RawURLEncoding.EncodeToString(value[:])
}
func (index *Index) Reset() {
	index.Epoch = randomID()
	_, _ = rand.Read(index.secret[:])
	index.DelegateSource = Source{}
	index.DelegateCursor = delegatestore.PageCursor{}
	index.DelegatePending = nil
	index.delegatePendingEnds = nil
	index.delegatePendingComplete = false
	index.delegatePendingPosition = 0
	index.delegateSequence = 0
	index.DelegateKeys = nil
	index.Delegates = make(delegatestore.State)
	index.DelegateOffsets = make(map[string]int64)
	index.DelegateComplete = false
	index.Jobs = make(map[string]*JobIndex)
	index.SummaryOwner = ""
	index.walks = make(map[string]*Walk)
	index.walkOrder = nil
	index.Progress = 0
}
func (index *Index) Token(params appwire.SessionActivityListParams, resource appwire.SessionActivityResource, sessionID string, maxTokenBytes int) (Token, *Walk, error) {
	token := Token{Epoch: index.Epoch, SessionID: sessionID, Resource: resource, Scope: params.Scope}
	if params.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(params.Cursor)
		if err != nil || len(raw) < sha256.Size || len(raw) > maxTokenBytes {
			return token, nil, appwire.InvalidParams("invalid session activity cursor")
		}
		if err = json.Unmarshal(raw[sha256.Size:], &token); err != nil {
			return token, nil, appwire.InvalidParams("invalid session activity cursor")
		}
		if token.SessionID != sessionID || token.Resource != resource || token.Scope != params.Scope {
			return token, nil, appwire.InvalidParams("cursor belongs to another session, resource or scope")
		}
		if token.Epoch != index.Epoch {
			return token, nil, appwire.SessionActivityCursorStale()
		}
		mac := hmac.New(sha256.New, index.secret[:])
		_, _ = mac.Write(raw[sha256.Size:])
		if !hmac.Equal(raw[:sha256.Size], mac.Sum(nil)) {
			return token, nil, appwire.InvalidParams("invalid session activity cursor")
		}
		walk := index.walks[token.Walk]
		if walk == nil {
			return token, nil, appwire.SessionActivityCursorStale()
		}
		return token, walk, nil
	}
	token.Walk = randomID()
	walk := &Walk{cutoffs: make(map[string]int64)}
	index.walks[token.Walk] = walk
	index.walkOrder = append(index.walkOrder, token.Walk)
	if len(index.walkOrder) > maxWalks {
		delete(index.walks, index.walkOrder[0])
		index.walkOrder = index.walkOrder[1:]
	}
	return token, walk, nil
}
func (index *Index) Encode(token Token) string {
	token.Progress = index.Progress
	raw, _ := json.Marshal(token)
	mac := hmac.New(sha256.New, index.secret[:])
	_, _ = mac.Write(raw)
	return base64.RawURLEncoding.EncodeToString(append(mac.Sum(nil), raw...))
}

func InsertKey(keys []Key, key Key) []Key {
	at, found := slices.BinarySearchFunc(keys, key, Key.compare)
	if found {
		return keys
	}
	return slices.Insert(keys, at, key)
}
func DelegateKeys(state delegatestore.State) []Key {
	keys := make([]Key, 0, len(state))
	for id, row := range state {
		if row != nil {
			keys = append(keys, CreationKey(row.CreatedAt, id))
		}
	}
	slices.SortFunc(keys, Key.compare)
	return keys
}
