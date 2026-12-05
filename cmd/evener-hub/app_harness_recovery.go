package hub

import (
	"errors"
	"os"
	"path/filepath"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpinstall"
)

// Hashes are expensive. Polls share one recovery inspection of each published
// directory. Explicit actions always verify the current files before using them.
type harnessInspection struct {
	dir               os.FileInfo
	privateExecutable bool
	pending, damaged  bool
	component         string
}

func (h *harnessAdmin) recovery(root string, privateExecutable bool, r *appwire.HarnessEntry) {
	if r.Recipe == nil {
		return
	}
	dir, err := os.Lstat(filepath.Join(root, "harnesses", r.ID))
	h.mu.Lock()
	defer h.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		delete(h.inspections, r.ID)
		return
	}
	if err != nil {
		r.RepairRequired = true
		return
	}
	i := h.inspections[r.ID]
	if i == nil || i.privateExecutable != privateExecutable || !os.SameFile(i.dir, dir) || i.dir.ModTime() != dir.ModTime() {
		if h.inspections == nil {
			h.inspections = make(map[string]*harnessInspection)
		}
		i = &harnessInspection{dir: dir, privateExecutable: privateExecutable, pending: true}
		h.inspections[r.ID] = i
		go h.inspect(root, r.ID, i)
	}
	r.Inspecting = i.pending
	r.RepairRequired = i.damaged
	r.RepairComponent = i.component
}

func (h *harnessAdmin) inspect(root, id string, i *harnessInspection) (bool, error) {
	h.hashMu.Lock()
	defer h.hashMu.Unlock()
	ok, err := acpinstall.Inspect(root, id)
	h.mu.Lock()
	defer h.mu.Unlock()
	if i == nil {
		i = h.inspections[id]
	}
	if i != nil {
		i.pending = false
		i.damaged = err != nil
		i.component = acpinstall.RepairComponent(err)
	}
	return ok, err
}
