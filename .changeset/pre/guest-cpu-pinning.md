---
"@erainfra/runtime": patch
---

Guests are no longer pinned to CPUs, and no longer see SMT siblings. v0.2.0-rc.27 pinned a guest to its own hyperthread siblings whenever one NUMA node had enough free CPUs, so a 4 vCPU guest ran on two physical cores while the rest of the host idled. On ubuntu0 (32 cores, 64 threads) four pinned processes signed 9100 RSA-2048 signatures a second against 14300 unpinned, and payable's test shards used 60% more CPU time. The host scheduler places vCPU threads again, as it did up to v0.2.0-rc.26.
