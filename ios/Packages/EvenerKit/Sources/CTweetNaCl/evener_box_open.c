#define __STDC_WANT_LIB_EXT1__ 1
#include <string.h>

#include "CTweetNaCl.h"
#include "tweetnacl.h"

// TweetNaCl's crypto_box_open takes the NaCl C layout: 16 zero bytes before
// the authenticator, and it writes 32 zero bytes before the message. Callers
// of this module hold the wire layout (authenticator then ciphertext), so the
// padding is added and removed here.
int evener_box_open(unsigned char *message,
                    const unsigned char *boxed,
                    size_t boxed_length,
                    const unsigned char nonce[24],
                    const unsigned char sender_public_key[32],
                    const unsigned char recipient_secret_key[32]) {
  if (boxed_length < crypto_box_BOXZEROBYTES || boxed_length > EVENER_BOX_MAX_BOXED_BYTES) {
    return EVENER_BOX_OPEN_FAILED;
  }

  // A low-order sender key makes the X25519 shared secret all zeros, which
  // anyone can compute. Refuse it before trusting the authenticator.
  unsigned char shared[32];
  unsigned char nonzero = 0;
  crypto_scalarmult(shared, recipient_secret_key, sender_public_key);
  for (size_t i = 0; i < sizeof shared; i++) {
    nonzero |= shared[i];
  }
  memset_s(shared, sizeof shared, 0, sizeof shared);
  if (nonzero == 0) {
    return EVENER_BOX_OPEN_LOW_ORDER_KEY;
  }

  unsigned char padded[crypto_box_BOXZEROBYTES + EVENER_BOX_MAX_BOXED_BYTES];
  unsigned char opened[crypto_box_BOXZEROBYTES + EVENER_BOX_MAX_BOXED_BYTES];
  size_t padded_length = crypto_box_BOXZEROBYTES + boxed_length;
  memset(padded, 0, crypto_box_BOXZEROBYTES);
  memcpy(padded + crypto_box_BOXZEROBYTES, boxed, boxed_length);

  int result = crypto_box_open(opened, padded, padded_length, nonce, sender_public_key, recipient_secret_key);
  if (result == 0) {
    memcpy(message, opened + crypto_box_ZEROBYTES, padded_length - crypto_box_ZEROBYTES);
  }
  memset_s(opened, sizeof opened, 0, sizeof opened);
  return result == 0 ? EVENER_BOX_OPEN_OK : EVENER_BOX_OPEN_FAILED;
}
