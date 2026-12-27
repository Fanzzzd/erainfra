---
"@erainfra/runtime": patch
"@erainfra/agent": patch
"@erainfra/backend": patch
---

A Worker whose containerd stops answering no longer keeps taking jobs. The runtime waited without a limit for containerd to make a guest's root snapshot; it now gives up after 2 minutes and fails its `containerd-snapshotter` check until containerd answers. The Action Runner Agent checks readiness again as soon as a Firecracker Attempt fails, not at the next check up to 6 hours later. Independently, the control plane stops choosing a Worker on which Firecracker Attempts have been waiting or failing for more than 7 minutes with none started, so `/runs-on` answers the fallback, and stranded job recovery treats that Worker as gone. On 2026-12-26 a hung `dmsetup` stopped every start on ubuntu0 while the Worker still reported ready.
