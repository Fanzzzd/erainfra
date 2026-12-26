---
"@erainfra/runtime": patch
"@erainfra/cache-service": patch
---

Jobs in a repository whose name starts with `.`, `_` or `-`, such as an organization's `.github` repository, get the job cache. The cache service and the guest refused the name.
