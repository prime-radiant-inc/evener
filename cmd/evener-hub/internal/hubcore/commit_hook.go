package hubcore

// CommitHook holds one post-commit callback of the stores and controllers
// that publish a changed value after a write lands. The hook performs no
// synchronization of its own: the host keeps registration safe against
// firing - most hold their mutex across registration, the rest wire the
// callback before any fire can run - and picks the firing discipline its
// contract needs.
//
//   - EmitCommitted fires while the host still holds its lock, for hosts
//     whose broadcast must serialize with the write it follows.
//   - FireOutside releases the host's lock and then fires, for hosts whose
//     callback may re-enter the store. Call it while the lock is still held.
type CommitHook[T any] struct {
	onCommitted func(T)
}

// OnCommitted registers the callback. Nil disables it.
func (h *CommitHook[T]) OnCommitted(fn func(T)) {
	h.onCommitted = fn
}

// EmitCommitted fires the registered callback, if any, with value. Firing
// without one is a no-op.
func (h *CommitHook[T]) EmitCommitted(value T) {
	if h.onCommitted != nil {
		h.onCommitted(value)
	}
}

// FireOutside reads the registered callback, runs release, then fires the
// callback with value when keep is true and one is registered. The host must
// call this while still holding the lock that guards registration: the
// callback is read before release runs, so the fire cannot observe a
// registration that lands after the host let go of the lock.
func (h *CommitHook[T]) FireOutside(keep bool, release func(), value T) {
	onCommitted := h.onCommitted
	release()
	if keep && onCommitted != nil {
		onCommitted(value)
	}
}

// onChangeHook is the payload-less form of CommitHook: the embedding store
// signals that something changed without carrying a value, and Fire
// additionally reports whether a callback ran.
type onChangeHook struct {
	fn func()
}

// Set registers the callback. Nil disables it.
func (h *onChangeHook) Set(fn func()) {
	h.fn = fn
}

// Fire runs the registered callback, if any, and reports whether one ran.
// Registration must be ordered before any concurrent Fire, or guarded by the
// host's own lock; the hook synchronizes nothing.
func (h *onChangeHook) Fire() bool {
	if h.fn != nil {
		h.fn()
		return true
	}
	return false
}

// FireOutside is the payload-less FireOutside of CommitHook: read the
// callback, run release, then fire it when keep is true. The host must call
// this while still holding the lock that guards registration.
func (h *onChangeHook) FireOutside(keep bool, release func()) bool {
	fn := h.fn
	release()
	if keep && fn != nil {
		fn()
		return true
	}
	return false
}
