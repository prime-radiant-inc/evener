package hub

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpinstall"
)

// Polls share byte verification until the publication's identity or its
// recorded shape changes. Explicit actions always verify the current bytes
// before use.
type harnessInspection struct {
	dir               os.FileInfo
	privateExecutable bool
	pending, damaged  bool
	component         string
	signal            string
	scanning          bool
	nextScan          time.Time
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
	}
	// An operation rewrites this tree; a scan started inside its window would
	// record the intermediate state as damage.
	if op, ok := h.operations[r.ID]; ok && operationActive(op) {
		return
	}
	if !i.scanning && !time.Now().Before(i.nextScan) {
		i.scanning = true
		go func(id string) {
			// inspect records failures in i for the next inventory poll.
			_, _ = h.inspect(root, id, i)
		}(r.ID)
	}
	r.Inspecting = i.pending
	r.RepairRequired = i.damaged
	r.RepairComponent = i.component
	if privateExecutable && !r.LaunchBlocked && i.damaged {
		r.RepairRequired, r.RepairComponent = false, ""
	}
}

func (h *harnessAdmin) inspect(root, id string, i *harnessInspection) (bool, error) {
	h.hashMu.Lock()
	defer h.hashMu.Unlock()
	signal := acpinstall.RecordedFilesFingerprint(root, id)
	if i != nil {
		h.mu.Lock()
		defer func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			i.scanning = false
			i.nextScan = time.Now().Add(5 * time.Second)
		}()
		if !i.pending && i.signal == signal {
			h.mu.Unlock()
			return false, nil
		}
		i.pending = true
		h.mu.Unlock()
	}
	ok, err := acpinstall.Inspect(root, id)
	h.mu.Lock()
	defer h.mu.Unlock()
	if i == nil {
		i = h.inspections[id]
	}
	if i != nil {
		i.signal = signal
		i.pending = false
		i.damaged = err != nil
		i.component = acpinstall.RepairComponent(err)
		if err != nil && i.privateExecutable {
			if check, ok := h.checks[id]; ok {
				delete(h.checks, id)
				if h.operations[id].ID == check.opID {
					delete(h.operations, id)
				}
			}
		}
	}
	return ok, err
}
