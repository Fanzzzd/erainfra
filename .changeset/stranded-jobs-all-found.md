---
"@erainfra/backend": patch
---

Stranded job recovery finds the stranded jobs of a Profile while another Profile has a long backlog of waiting jobs. It used to look at the 50 oldest waiting jobs of all Profiles only.
