package identifier

import "testing"

// A hub matches a repeated delivery against IDs it recorded earlier, so the
// derivation of a delivery ID from its inputs must never change between hub
// restarts and upgrades. This case pins one input triple and the ID it derives.
const (
	pinnedDeliveryMessageID = "02wMz5TxvEMoJEDTDGOTil"
	pinnedDeliveryReceiver  = "receiver-a"
	pinnedDeliveryHubID     = "hub-a"
	pinnedDeliveryID        = "3nwQp6Ivr615kvlMD29u6Y"
)

type deliveryInputs struct {
	messageID   string
	receiverRef string
	hubID       string
}

func (in deliveryInputs) derive() (string, error) {
	return DeriveDeliveryID(in.messageID, in.receiverRef, in.hubID)
}

func TestDeriveDeliveryIDIsStableAndDistinct(t *testing.T) {
	pinned := deliveryInputs{pinnedDeliveryMessageID, pinnedDeliveryReceiver, pinnedDeliveryHubID}
	got, err := pinned.derive()
	if err != nil {
		t.Fatal(err)
	}
	if got != pinnedDeliveryID {
		t.Fatalf("DeriveDeliveryID(%q, %q, %q) = %q, want %q", pinned.messageID, pinned.receiverRef, pinned.hubID, got, pinnedDeliveryID)
	}

	for name, other := range map[string]deliveryInputs{
		"another message ID": {"02wMz5TxvEMoJEDTDGOTiM", pinned.receiverRef, pinned.hubID},
		"another receiver":   {pinned.messageID, "receiver-b", pinned.hubID},
		"another hub":        {pinned.messageID, pinned.receiverRef, "hub-b"},
	} {
		t.Run(name, func(t *testing.T) {
			id, err := other.derive()
			if err != nil {
				t.Fatal(err)
			}
			if err := ValidateClientMutationID(id); err != nil {
				t.Fatalf("derived ID %q is not a client mutation ID: %v", id, err)
			}
			if id == pinnedDeliveryID {
				t.Fatalf("delivery %q shares the pinned delivery's ID %q", name, id)
			}
		})
	}
}

func TestDeriveDeliveryIDRefusesEmptyInput(t *testing.T) {
	for name, input := range map[string]deliveryInputs{
		"message ID":   {"", pinnedDeliveryReceiver, pinnedDeliveryHubID},
		"receiver ref": {pinnedDeliveryMessageID, "", pinnedDeliveryHubID},
		"hub ID":       {pinnedDeliveryMessageID, pinnedDeliveryReceiver, ""},
	} {
		t.Run(name, func(t *testing.T) {
			id, err := input.derive()
			if err == nil {
				t.Fatalf("accepted an empty %s and returned %q", name, id)
			}
			if id != "" {
				t.Fatalf("returned %q alongside the error", id)
			}
		})
	}
}
