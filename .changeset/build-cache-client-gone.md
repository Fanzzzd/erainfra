---
"@erainfra/runtime": patch
---

Stopping a `turbo` or `go` process in the middle of a cache request no longer switches the job's build cache off for up to 30 seconds. The proxy in the guest took the dropped request for a cache service that is down. A client that waited more than 5 seconds still counts as a sign of a service that hangs.
