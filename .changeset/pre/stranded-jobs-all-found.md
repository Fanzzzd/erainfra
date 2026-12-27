---
"@erainfra/backend": patch
---

Stranded job recovery handles the longest-waiting jobs first, over all Profiles, and stops at 50 jobs a minute. It used to look at the 50 oldest waiting jobs only, so the backlog of a Profile with a ready Worker could hide the stranded jobs of another Profile.
