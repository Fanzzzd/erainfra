---
"@erainfra/agent": patch
---

A Worker keeps taking jobs for a ready Profile while it checks that Profile again, and prepares a new Image Release at once when it is pinned during a check. On a Docker Worker, a readiness probe no longer holds cores an Attempt needs, and an Attempt ends when the docker client exits before it reads the job's configuration.
