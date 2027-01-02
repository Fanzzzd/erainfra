---
"@erainfra/backend": patch
---

The Rightsize page and the operator API's Rightsize report load faster on a Postgres-backed deployment. The query read up to 2,000 Attempts one at a time and now reads them together. The suggestions are the same.
