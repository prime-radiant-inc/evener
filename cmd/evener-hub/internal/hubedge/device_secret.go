package hubedge

import (
	"context"
	"crypto/rand"
	"time"
)

// deviceSecretLifetime is how long a secret that no device has used keeps
// working. A device may save its secret and first reach the hub much later.
const deviceSecretLifetime = 30 * 24 * time.Hour

// CreateDeviceSecret returns a secret for one phone or other device, which works
// as a bearer credential and in an /auth/<secret> link. Its first use starts a
// sign-in that lasts until it is revoked. Until then, signing out the sign-in
// that ctx's request came from cancels it.
func (b *BrowserSessions) CreateDeviceSecret(ctx context.Context) string {
	creator := SignInID(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.sessions[creator]; creator != "" && !ok {
		return rand.Text() // signed out since the request began, so the secret never works
	}
	secret, err := b.addDevice(browserSession{Creator: creator})
	if err != nil {
		b.log.Warn("pairing link works only until the hub restarts", "path", b.path, "error", err)
	}
	return secret
}

// PairDevice returns the secret of a device its user approved, listed under
// name. It fails, and pairs nothing, when the secret cannot be stored, because
// the device would save one that a hub restart ends.
func (b *BrowserSessions) PairDevice(name string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	secret, err := b.addDevice(browserSession{Name: name})
	if err != nil {
		delete(b.sessions, hashBrowserSecret(secret))
		return "", err
	}
	return secret, nil
}

// addDevice stores device, unused, under a new secret. The secret works even
// when saving it fails; the error says it will not outlive this process. The
// caller holds b.mu.
func (b *BrowserSessions) addDevice(device browserSession) (string, error) {
	secret := rand.Text()
	device.CreatedAt = time.Now()
	b.sessions[hashBrowserSecret(secret)] = device
	return secret, b.save(device.CreatedAt)
}
