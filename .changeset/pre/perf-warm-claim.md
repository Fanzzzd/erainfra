---
"@erainfra/runtime": minor
---

A claimed warm guest starts its job sooner. The guest receives its claim within milliseconds, adds the cache proxy's certificate to the trust store directly instead of running `update-ca-certificates`, and runs its independent setup steps in parallel.
