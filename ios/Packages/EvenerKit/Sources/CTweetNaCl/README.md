# CTweetNaCl

TweetNaCl, the public-domain NaCl implementation by Bernstein, van Gastel,
Janssen, Lange, Schwabe and Smetsers, release 20140427. HubPairing uses it to
open the pairing envelope, a NaCl box that CryptoKit cannot open.

Upstream:

- https://tweetnacl.cr.yp.to/20140427/tweetnacl.c
- https://tweetnacl.cr.yp.to/20140427/tweetnacl.h

`tweetnacl.c` and `tweetnacl.h` are unmodified. SHA-256:

```
02e65bc3013ff2168983365e55906bc783c4c7e0a60d8100f17bb303a17175c4  tweetnacl.c
43f29ad721d9927b747b0100ab4160c119e7bb180c7c98a66e4bf79d31244287  tweetnacl.h
```

Check them with `shasum -a 256 tweetnacl.c tweetnacl.h` in this directory.
Both hashes match the files served at the URLs above.

The other files are ours:

- `tweetnacl_build.c` compiles `tweetnacl.c`, silencing the 64-to-32-bit
  narrowing warnings its limb arithmetic raises, so the upstream file stays
  byte-for-byte as published.
- `randombytes.c` supplies the `randombytes` TweetNaCl expects, from
  `arc4random_buf`.
- `evener_box_open.c` and `include/CTweetNaCl.h` expose the one operation
  HubPairing needs: open a box held in its wire layout (authenticator, then
  ciphertext), refusing a low-order sender key.
