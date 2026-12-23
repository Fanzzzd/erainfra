---
"@erainfra/runtime": minor
---

`/install --role worker-host --update` replaces the Firecracker runtime on a provisioned Worker in one command. It checks the new network policy against the host first, waits for running jobs, keeps every host setting, and rolls back a runtime that fails readiness. Re-provisioning a host also skips CNI plugins that are already at the pinned version.
