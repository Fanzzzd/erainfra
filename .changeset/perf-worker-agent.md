---
"@erainfra/agent": minor
---

Worker, Node and controller operations run in parallel where they are independent: readiness probes, mesh reconciliation and scale-up. The Docker executor assigns each job CPUs from one NUMA node and keeps hyperthread pairs together. Node mesh changes revoke removed gateway routes before they apply.
