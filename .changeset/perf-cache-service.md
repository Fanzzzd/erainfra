---
"@erainfra/runtime": minor
---

The cache service answers misses, batch queries and Go cache requests with parallel store calls, and shares one store read between concurrent requests for the same entry.
