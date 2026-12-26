---
"@erainfra/backend": patch
---

On a Firecracker Worker, one `dmsetup` call that never returns no longer blocks every later job start. The dedicated containerd now stops a call after 60 seconds, reports the error and logs it (`journalctl -t runner-center-dmsetup`). Rerun the provisioner to install it on an existing Worker.
