// Compiles the unmodified upstream tweetnacl.c (excluded from the target's
// sources in Package.swift) without editing it. Its arithmetic narrows 64-bit
// limbs to int on purpose, which the toolchain's default warnings flag.
#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wshorten-64-to-32"
#include "tweetnacl.c"
#pragma clang diagnostic pop
