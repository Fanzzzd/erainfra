---
"@erainfra/backend": patch
---

`/api/v1/attempts?repo=` no longer reads the Attempts of differently named repositories when no Profile or state is given. It used to read every newer Attempt of the fleet first, so a quiet repository could return an empty page with a cursor. Repositories of the same name under other owners are still read and then filtered out. The deploy adds one index and needs no data migration. A list that was being paged during the deploy may have to start again from the first page.
