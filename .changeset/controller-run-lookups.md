---
"@erainfra/controller": patch
---

The controller finds a job's Runner in a workflow run with more than 100 jobs, so those jobs get their cache facts before JobStarted arrives too. A GitHub lookup shared by two jobs of one run no longer fails the second job when the first one's time limit ends; the second looks again within its own.
