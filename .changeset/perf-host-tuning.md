---
"@erainfra/runtime": minor
---

The runtime can back guest memory with 2 MiB huge pages (`RC_HUGEPAGES=auto|2m|off`), places each guest on one NUMA node and on whole physical cores where they are free, and gives guests a VirtIO entropy device. The host provisioner tunes the network, memory and thin-pool device queues, and takes `--transparent-hugepages`, `--hugepages-gib` and `--cpu-governor`; each leaves the host as it is when unset. Without `--hugepages-gib` no memory is reserved. `--uninstall` removes every setting it wrote.
