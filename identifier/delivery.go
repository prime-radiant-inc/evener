package identifier

import (
	"crypto/sha256"
	"errors"

	"github.com/google/uuid"
)

// DeriveDeliveryID returns the ID of one delivery: the message messageID sent
// to receiverRef, a receiver owned by the hub whose hub ID is hubID. Every hub
// along the path derives the same ID from the same three values, so each one
// tells a repeated delivery from a new one without a shared counter, and two
// deliveries to one hub share an ID only when their message IDs and receivers
// match. The ID has the client mutation ID format.
//
// hubID is the receiving hub's verified hub ID, never a configured host alias:
// two host names can reach one hub, and they must not yield two IDs for one
// delivery.
func DeriveDeliveryID(messageID, receiverRef, hubID string) (string, error) {
	switch {
	case messageID == "":
		return "", errors.New("delivery message ID is empty")
	case receiverRef == "":
		return "", errors.New("delivery receiver ref is empty")
	case hubID == "":
		return "", errors.New("delivery hub ID is empty")
	}
	digest := sha256.Sum256([]byte(messageID + "\x00" + receiverRef + "\x00" + hubID))
	var value uuid.UUID
	copy(value[:], digest[:16])
	// A client mutation ID carries a UUIDv7 in the RFC 4122 variant, so the
	// hash takes that version and variant.
	value[6] = (value[6] & 0x0f) | 0x70
	value[8] = (value[8] & 0x3f) | 0x80
	return EncodeUUID(value), nil
}
