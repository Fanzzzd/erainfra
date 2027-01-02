---
"@erainfra/controller": patch
---

A job's cache facts reach the cache service sooner after the job starts: the controller reads them from GitHub in parallel, and asks again on its next poll, about a second later, when GitHub has not listed the Runner yet. The job's checkout and first cache request wait for these facts.
