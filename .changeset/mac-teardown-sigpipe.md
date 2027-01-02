---
"@erainfra/agent": patch
---

When a job on a macOS Worker times out and ignores the stop signal, the Worker no longer now and then takes it for a finished job and leaves its SSH client running on the host.
