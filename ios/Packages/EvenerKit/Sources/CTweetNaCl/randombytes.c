#include <stdlib.h>

// TweetNaCl leaves randombytes to the platform. arc4random_buf reads the
// kernel's cryptographically secure generator on Apple platforms and cannot
// fail. Only TweetNaCl's key generation calls this; opening a box does not.
void randombytes(unsigned char *buffer, unsigned long long length) {
  arc4random_buf(buffer, (size_t)length);
}
