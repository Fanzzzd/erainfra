---
"@erainfra/backend": minor
"@erainfra/runtime": minor
---

New and updated Firecracker Workers boot guest kernel 6.1.188 instead of 6.1.141. It provides `/dev/fuse` and `/dev/net/tun`, so jobs can mount an AppImage or sshfs and open a VPN tunnel. A Worker keeps its old kernel until its host provisioner runs again.
