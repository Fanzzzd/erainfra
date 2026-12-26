---
"@erainfra/backend": patch
---

On a Firecracker Worker, a udev confirmation that gets lost no longer blocks every later job start. `dmsetup` waited for it without a limit. A timer now ends such a wait after one to one and a half minutes and logs it (`journalctl -t runner-center-udev-wait`). Rerun the full provisioner to install it on an existing Worker.
