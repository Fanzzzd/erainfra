---
"@erainfra/runtime": patch
---

Guests mount their root filesystem with `noauto_da_alloc`. ext4 otherwise writes a file to disk as soon as it is renamed over or truncated. In a checkout, cache restore and `pnpm install` on ubuntu0 this cut the guest's disk writes from 96 to 32 MiB; the install took the same time.
