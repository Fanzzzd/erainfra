---
"@erainfra/backend": patch
---

`/runs-on` no longer sends jobs to the fallback because a Worker is over its start budget when that Worker holds a start for at most 30 seconds. The rule dates from a 120-second hold; ubuntu0 now holds for 20 seconds, and a hosted run costs minutes more than that. Of 1,500 answers from 2026-12-08 to 2026-12-25, 179 were `over-start-budget`. A Worker with the default 120-second hold is routed around as before.
