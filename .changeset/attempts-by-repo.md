---
"@erainfra/backend": patch
---

`/api/v1/attempts?repo=` reads only that repository's Attempts when no Profile or state is given. It used to read every newer Attempt of the other repositories first, so a quiet repository could return an empty page with a cursor. The deploy adds one index and needs no data migration. A list that was being paged during the deploy may have to start again from the first page.
