---
"@erainfra/backend": minor
---

The control plane reads fewer rows for each heartbeat, assignment, route and metrics scrape. The self-hosted platform re-runs only the subscriptions a write touches.
