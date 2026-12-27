---
"@erainfra/runtime": patch
---

Test reports keep two tests apart when their names or suites share their first 512 bytes. They were counted as one test, so a real failure beside a pass showed as flaky. The ids of tests whose name and suite are both at most 512 bytes do not change. A longer one gets a new id once: its earlier rows stay under the old id until the 30-day retention removes them, and its flaky count starts again. The guest writes the report, so this needs an Image Release built from this version.
