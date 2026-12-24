---
"@erainfra/runtime": patch
---

The start budget measures I/O pressure from the runtime's own cgroup, so only stalls of its guests hold new starts. Work on other disks of the host no longer does.
