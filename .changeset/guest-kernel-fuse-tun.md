---
"@erainfra/backend": minor
"@erainfra/runtime": minor
---

A newly provisioned Firecracker Worker boots guest kernel 6.1.188 instead of 6.1.141. It provides `/dev/fuse` and `/dev/net/tun`, so jobs can mount an AppImage or sshfs and open a VPN tunnel. An existing Worker keeps its old kernel until you drain it and run its host provisioner in full; `--update` does not change the guest kernel.
