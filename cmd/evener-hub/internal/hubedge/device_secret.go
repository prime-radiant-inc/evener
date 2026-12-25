package hubedge

import (
	"context"
	"crypto/rand"
	"time"
)

// CreateDeviceSecret returns a secret for one phone or other device, which works
// as a bearer credential and in an /auth/<secret> link. Its first use starts a
// session that lasts until it is revoked. Unused, it stops working like a
// sign-in code does, and nothing about it is stored.
func (b *BrowserSessions) CreateDeviceSecret(ctx context.Context) string {
	secret, _ := b.issue(ctx, b.devices)
	return secret
}

// startDevice starts the session of an unused device secret and reports whether
// key names one that still works. The caller holds b.mu.
func (b *BrowserSessions) startDevice(key, userAgent string, now time.Time) bool {
	device, ok := b.devices[key]
	if !ok || !b.works(device, now) {
		return false
	}
	delete(b.devices, key)
	if err := b.add(key, userAgent, now); err != nil {
		b.log.Warn("device paired only until the hub restarts", "path", b.path, "error", err)
	}
	return true
}

// PairDevice returns the secret of a device its user approved, listed under
// name. Its session exists from the start, because a device may save the secret
// and first connect much later. For the same reason it fails, and pairs
// nothing, when the session cannot be stored.
func (b *BrowserSessions) PairDevice(name string) (string, error) {
	secret := rand.Text()
	key := hashBrowserSecret(secret)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.add(key, name, time.Now()); err != nil {
		delete(b.sessions, key)
		return "", err
	}
	return secret, nil
}
