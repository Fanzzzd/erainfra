---
"@erainfra/cache-service": patch
---

A cache save survives a block that the client sends twice. An Azure client that loses the answer to a block sends the block again under the same id, and the cache service deleted the bytes it had just written, so the commit answered 503 on every try and the save was lost. A block that takes an entry past `ERAINFRA_CACHE_MAX_ENTRY_BYTES` is now answered 413 instead of 503, so the client stops sending it, and its bytes leave the disk at once.
