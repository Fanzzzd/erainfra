---
"@erainfra/runtime": patch
---

Guests mount their root filesystem with `noauto_da_alloc`. ext4 otherwise flushes a file that replaces another by rename, or is rewritten after a truncate. On ubuntu0 a guest wrote 32 MiB instead of 96 to its disk from the start of a job through a checkout, cache restore and `pnpm install`; the install took the same time.
