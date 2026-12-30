package job

import (
	"context"
	"sync"
	"time"
)

type StartOnlyContext struct {
	parent     context.Context
	done       chan struct{}
	detach     chan struct{}
	cancelOnce sync.Once
	detachOnce sync.Once
	mu         sync.Mutex
	err        error
	detached   bool
}

func NewStartOnlyContext(parent context.Context) (*StartOnlyContext, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx := &StartOnlyContext{
		parent: parent,
		done:   make(chan struct{}),
		detach: make(chan struct{}),
	}
	if err := parent.Err(); err != nil {
		ctx.Cancel(err)
		return ctx, ctx.detachStart
	}
	go func() {
		select {
		case <-parent.Done():
			ctx.Cancel(parent.Err())
		case <-ctx.detach:
		}
	}()
	return ctx, ctx.detachStart
}

func (c *StartOnlyContext) Deadline() (time.Time, bool) {
	return c.parent.Deadline()
}

func (c *StartOnlyContext) Done() <-chan struct{} {
	return c.done
}

func (c *StartOnlyContext) Err() error {
	select {
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.err
	default:
		return nil
	}
}

func (c *StartOnlyContext) Value(key any) any {
	return c.parent.Value(key)
}

func (c *StartOnlyContext) DetachAfterStart() {
	c.detachStart()
}

func (c *StartOnlyContext) Cancel(err error) {
	if err == nil {
		err = context.Canceled
	}
	c.cancelOnce.Do(func() {
		c.mu.Lock()
		if c.detached {
			c.mu.Unlock()
			return
		}
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *StartOnlyContext) detachStart() {
	c.detachOnce.Do(func() {
		c.mu.Lock()
		c.detached = true
		c.mu.Unlock()
		close(c.detach)
	})
}
