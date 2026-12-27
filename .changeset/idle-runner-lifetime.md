---
"@erainfra/backend": patch
---

An idle Runner kept by `minRunners` now stays until it takes a job, for at most 2 hours. The reconciler used to end it after 45 minutes and record a failed Attempt, "Executor did not become usable within 45 minutes", although its guest was healthy. A guest that sent no network traffic, has no recent resource samples, or runs an image the Profile no longer uses keeps the 45-minute limit.
