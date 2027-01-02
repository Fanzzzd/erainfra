---
"@erainfra/runtime": minor
---

With `RC_LOG_RELAY=on` on a Worker, a guest uploads a job's step logs to GitHub in parallel, so a job far from GitHub completes sooner after its last step. It is off by default and needs a guest image from this release.
