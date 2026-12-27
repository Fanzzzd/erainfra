---
"@erainfra/backend": patch
---

The dashboard's Workers page works again for a Worker that reports a start budget. Since such a Worker's first heartbeat, `machines.list` failed its own return check on the `startBudget` field, so the page showed an error. The check now takes its fields from the schema.
