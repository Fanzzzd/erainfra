---
"@erainfra/runtime": minor
---

A git seed saved after a depth-limited checkout holds only the tip of the default branch, not the tip of every branch. A repository with many branches gets a smaller seed, so its checkouts wait less for the import. This runs in the guest, so it needs a new Image Release.
