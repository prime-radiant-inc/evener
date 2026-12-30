package agent

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"

	"primeradiant.com/evener/agent/internal/activityquery"
)

const sessionActivityCacheRoots = 32

type sessionActivityIndex struct {
	activityquery.Index
	scanCalls uint64

	revision atomic.Uint64

	gate       chan struct{}
	key        string
	element    *list.Element
	controller *delegateTreeController
}

var sessionActivityIndexes = struct {
	sync.Mutex
	entries map[string]*sessionActivityIndex
	order   list.List
}{entries: make(map[string]*sessionActivityIndex)}

func acquireSessionActivityIndex(ctx context.Context, key string, controller *delegateTreeController) (*sessionActivityIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sessionActivityIndexes.Lock()
	index := sessionActivityIndexes.entries[key]
	if index == nil || index.controller != controller {
		if index != nil {
			sessionActivityIndexes.order.Remove(index.element)
		}
		index = &sessionActivityIndex{gate: make(chan struct{}, 1), key: key, controller: controller}
		index.Reset()
		index.element = sessionActivityIndexes.order.PushFront(index)
		sessionActivityIndexes.entries[key] = index
	} else {
		sessionActivityIndexes.order.MoveToFront(index.element)
	}
	for len(sessionActivityIndexes.entries) > sessionActivityCacheRoots {
		oldest := sessionActivityIndexes.order.Back()
		cached := oldest.Value.(*sessionActivityIndex)
		delete(sessionActivityIndexes.entries, cached.key)
		sessionActivityIndexes.order.Remove(oldest)
	}
	sessionActivityIndexes.Unlock()
	select {
	case index.gate <- struct{}{}:
		return index, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (index *sessionActivityIndex) release() { <-index.gate }
