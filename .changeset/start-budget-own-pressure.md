---
"@erainfra/runtime": patch
---

The start budget measures I/O pressure from the cgroups of the runtime and containerd, so only stalls of guests and image work hold new starts. Work on other disks of the host no longer does.
