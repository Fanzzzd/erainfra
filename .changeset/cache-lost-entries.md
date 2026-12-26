---
"@erainfra/cache-service": patch
---

The cache service loses fewer entries and hits:

- A restore by prefix returns the newest match when more than 256 entries share the prefix. It read only the first listing page, in key order.
- A restore whose newest match has lost its blob returns the next older match instead of a miss. The log line now ends in `reading past it`.
- A v1 commit is refused with 400 when a chunk in the middle never arrived. It was saved with zeros in the gap.
- A save that runs out of its time budget still tells the store to discard the parts already uploaded.
- An oversized git seed from a ref other than the default branch backs off for two, four and at most seven days after each further refusal, as documented. It started again at one day each time.
