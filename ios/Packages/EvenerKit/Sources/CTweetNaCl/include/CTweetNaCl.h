#ifndef EVENER_CTWEETNACL_H
#define EVENER_CTWEETNACL_H

#include <stddef.h>

/// The largest boxed message evener_box_open accepts: the authenticator plus
/// ciphertext. A pairing envelope is at most 1152 bytes in total, so its box
/// is always smaller than this.
#define EVENER_BOX_MAX_BOXED_BYTES 1152

#define EVENER_BOX_OPEN_OK 0
/// The box failed authentication, or a length was out of range.
#define EVENER_BOX_OPEN_FAILED -1
/// The sender's key is a low-order point: the shared secret is all zeros.
#define EVENER_BOX_OPEN_LOW_ORDER_KEY -2

/// Opens a NaCl box (X25519, XSalsa20, Poly1305), as Go's nacl/box Open and
/// tweetnacl-js nacl.box.open do.
///
/// `boxed` is the 16-byte Poly1305 authenticator followed by the ciphertext,
/// `boxed_length` bytes in all, between 16 and EVENER_BOX_MAX_BOXED_BYTES.
/// On success `message` receives `boxed_length - 16` bytes. On failure
/// `message` is left untouched. Scratch buffers holding plaintext or the
/// shared secret are cleared before returning.
int evener_box_open(unsigned char *message,
                    const unsigned char *boxed,
                    size_t boxed_length,
                    const unsigned char nonce[24],
                    const unsigned char sender_public_key[32],
                    const unsigned char recipient_secret_key[32]);

#endif
