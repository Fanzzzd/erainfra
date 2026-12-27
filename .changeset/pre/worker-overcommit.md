---
"@erainfra/backend": minor
"@erainfra/agent": minor
---

An admin can let a Worker's Firecracker guests reserve more than 90% of its CPUs and memory with `machines:setOvercommit`. The default does not change. On ubuntu0, guests that reserved 53 or more vCPUs used 24 on average, and jobs then went to the slower hosted fallback. The Action Runner Agent no longer holds a CPU range for a Firecracker guest: the guest was never pinned to it, and an Attempt could fail with `CoreExhaustedError` after the control plane had placed it.
