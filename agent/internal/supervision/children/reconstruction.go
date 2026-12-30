package children

// Reconstruction shares one leader's result with every waiter for that child.
type Reconstruction[C comparable] struct {
	done  chan struct{}
	child C
	err   error
}

func (p *Reconstruction[C]) Wait() (C, error) {
	<-p.done
	return p.child, p.err
}

// BeginReconstruction joins a pending restore even if the child is already
// published: its leader may still be completing side effects.
func (r *Registry[C]) BeginReconstruction(id string) (C, *Reconstruction[C], bool, error) {
	var zero C
	if r.closing {
		return zero, nil, false, errClosing
	}
	if p := r.pending[id]; p != nil {
		return zero, p, false, nil
	}
	if existing := r.members[id]; existing != zero {
		return existing, nil, false, nil
	}
	if r.pending == nil {
		r.pending = make(map[string]*Reconstruction[C])
	}
	p := &Reconstruction[C]{done: make(chan struct{})}
	r.pending[id] = p
	return zero, p, true, nil
}

func (r *Registry[C]) FinishReconstruction(id string, p *Reconstruction[C], child C, err error) {
	if r.pending[id] == p {
		delete(r.pending, id)
	}
	p.child = child
	p.err = err
	close(p.done)
}

func (r *Registry[C]) PendingCount() int { return len(r.pending) }

// Reconstructions is a snapshot to join outside the parent's lock.
type Reconstructions[C comparable] []*Reconstruction[C]

func (r *Registry[C]) Pending() Reconstructions[C] {
	pending := make(Reconstructions[C], 0, len(r.pending))
	for _, p := range r.pending {
		pending = append(pending, p)
	}
	return pending
}

func (pending Reconstructions[C]) Wait() {
	for _, p := range pending {
		_, _ = p.Wait()
	}
}
