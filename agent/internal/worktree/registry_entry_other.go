//go:build !linux && !darwin

package worktree

import "errors"

// registryEntry has no implementation off Linux and Darwin, which are the only
// platforms Evener ships for.
type registryEntry struct{ path string }

func openRegistryEntry(string, string) (*registryEntry, error) { return nil, errors.ErrUnsupported }
func (e *registryEntry) Close()                                {}
func (e *registryEntry) file(name string) string               { return e.path + "/" + name }
func (e *registryEntry) read(string) ([]byte, error)           { return nil, errors.ErrUnsupported }
func (e *registryEntry) create(string, []byte) error           { return errors.ErrUnsupported }
func (e *registryEntry) replace(string, []byte) error          { return errors.ErrUnsupported }
func (e *registryEntry) rename(string, string) error           { return errors.ErrUnsupported }
func (e *registryEntry) link(string, string) error             { return errors.ErrUnsupported }
func (e *registryEntry) remove(string) error                   { return errors.ErrUnsupported }
